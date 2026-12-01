package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
)

// Keys are optional for backwards compatibility and global to money-changing endpoints.
// With one database connection, simultaneous requests wait for the active transaction
// before checking the key. No in-memory cache or lock is required.
func executeMoneyRequest(w http.ResponseWriter, r *http.Request, db *sql.DB, fingerprint string, apply func(*sql.Tx) (any, error)) {
	keys := r.Header.Values("Idempotency-Key")
	key := r.Header.Get("Idempotency-Key")
	if len(keys) > 1 || (len(keys) == 1 && !validIdempotencyKey(key)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Idempotency-Key must be a single value of 1 to 128 visible ASCII characters without spaces"})
		return
	}
	digest := sha256.Sum256([]byte(fingerprint))
	requestHash := hex.EncodeToString(digest[:])
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		serverError(w, err)
		return
	}
	defer tx.Rollback()
	if key != "" {
		var savedHash string
		var status int
		var body []byte
		err := tx.QueryRowContext(r.Context(), `SELECT request_hash, response_status, response_body
			FROM idempotency_requests WHERE key = ?`, key).Scan(&savedHash, &status, &body)
		switch {
		case err == nil:
			// Release the connection before writing a response to the client.
			if err := tx.Rollback(); err != nil {
				serverError(w, err)
				return
			}
			if savedHash != requestHash {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "Idempotency-Key was already used for a different request"})
				return
			}
			writeSavedJSON(w, status, body)
			return
		case !errors.Is(err, sql.ErrNoRows):
			serverError(w, err)
			return
		}
	}
	result, err := apply(tx)
	if err != nil {
		// Refused and failed operations don't reserve a key or retain partial changes.
		tx.Rollback()
		switch {
		case errors.Is(err, errAccountNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, errInsufficientFunds), errors.Is(err, errBalanceOverflow), errors.Is(err, errDepositOverflow):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			serverError(w, err)
		}
		return
	}
	body, err := json.Marshal(result)
	if err != nil {
		serverError(w, err)
		return
	}
	body = append(body, '\n')
	if key != "" {
		_, err = tx.ExecContext(r.Context(), `INSERT INTO idempotency_requests
			(key, request_hash, response_status, response_body) VALUES (?, ?, ?, ?)`, key, requestHash, http.StatusOK, body)
		if err != nil {
			serverError(w, err)
			return
		}
	}
	// The balance changes and saved response either both commit or both roll back.
	if err := tx.Commit(); err != nil {
		serverError(w, err)
		return
	}
	writeSavedJSON(w, http.StatusOK, body)
}

func validIdempotencyKey(key string) bool {
	if len(key) == 0 || len(key) > 128 {
		return false
	}
	for i := range key {
		if key[i] < 33 || key[i] > 126 {
			return false
		}
	}
	return true
}

func writeSavedJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
