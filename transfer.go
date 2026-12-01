package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
)

type transferRequest struct {
	FromAccountID int64 `json:"fromAccountId"`
	ToAccountID   int64 `json:"toAccountId"`
	AmountPaise   int64 `json:"amountPaise"`
}

type transferResult struct {
	From account `json:"from"`
	To   account `json:"to"`
}

var (
	errAccountNotFound   = errors.New("account not found")
	errInsufficientFunds = errors.New("insufficient funds")
	errBalanceOverflow   = errors.New("transfer would exceed maximum balance")
	errDepositOverflow   = errors.New("deposit would exceed maximum balance")
)

func transferHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input transferRequest
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil || input.AmountPaise <= 0 ||
			input.FromAccountID <= 0 || input.ToAccountID <= 0 || input.FromAccountID == input.ToAccountID {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide distinct positive integer account IDs and a positive integer amountPaise within int64 range"})
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must contain exactly one JSON object"})
			return
		}
		fingerprint := "transfer:" + strconv.FormatInt(input.FromAccountID, 10) + ":" +
			strconv.FormatInt(input.ToAccountID, 10) + ":" + strconv.FormatInt(input.AmountPaise, 10)
		executeMoneyRequest(w, r, db, fingerprint, func(tx *sql.Tx) (any, error) {
			return transfer(r.Context(), tx, input)
		})
	}
}

// The caller commits the balances together with the optional idempotency record.
func transfer(ctx context.Context, tx *sql.Tx, input transferRequest) (transferResult, error) {
	result := transferResult{From: account{ID: input.FromAccountID}, To: account{ID: input.ToAccountID}}

	// Debit first with a conditional UPDATE: no separate read/check/write race.
	err := tx.QueryRowContext(ctx, `UPDATE accounts SET balance_paise = balance_paise - ?
		WHERE id = ? AND balance_paise >= ? RETURNING balance_paise`,
		input.AmountPaise, input.FromAccountID, input.AmountPaise).Scan(&result.From.BalancePaise)
	if errors.Is(err, sql.ErrNoRows) {
		return result, classifyUnchangedAccount(ctx, tx, input.FromAccountID, errInsufficientFunds)
	}
	if err != nil {
		return result, err
	}
	err = tx.QueryRowContext(ctx, `UPDATE accounts SET balance_paise = balance_paise + ?
		WHERE id = ? AND balance_paise <= ? RETURNING balance_paise`,
		input.AmountPaise, input.ToAccountID, math.MaxInt64-input.AmountPaise).Scan(&result.To.BalancePaise)
	if errors.Is(err, sql.ErrNoRows) {
		return result, classifyUnchangedAccount(ctx, tx, input.ToAccountID, errBalanceOverflow)
	}
	if err != nil {
		return result, err
	}
	return result, nil
}

func classifyUnchangedAccount(ctx context.Context, tx *sql.Tx, id int64, refusal error) error {
	var exists int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM accounts WHERE id = ?", id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return errAccountNotFound
	}
	if err != nil {
		return err
	}
	return refusal
}
