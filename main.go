package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type account struct {
	ID           int64 `json:"id"`
	BalancePaise int64 `json:"balancePaise"`
}

func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return nil, err
	}
	// One connection keeps this small service's database operations serialized.
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS accounts (
		id INTEGER PRIMARY KEY,
		balance_paise INTEGER NOT NULL DEFAULT 0
			CHECK (typeof(balance_paise) = 'integer' AND balance_paise >= 0)
	)`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func newHandler(db *sql.DB) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /accounts", func(w http.ResponseWriter, r *http.Request) {
		result, err := db.ExecContext(r.Context(), "INSERT INTO accounts DEFAULT VALUES")
		if err != nil {
			serverError(w, err)
			return
		}
		id, err := result.LastInsertId()
		if err != nil {
			serverError(w, err)
			return
		}
		w.Header().Set("Location", "/accounts/"+strconv.FormatInt(id, 10)+"/balance")
		writeJSON(w, http.StatusCreated, account{ID: id})
	})
	mux.HandleFunc("GET /accounts/{id}/balance", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account ID must be a positive integer"})
			return
		}
		a := account{ID: id}
		err = db.QueryRowContext(r.Context(), "SELECT balance_paise FROM accounts WHERE id = ?", id).Scan(&a.BalancePaise)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "account not found"})
			return
		}
		if err != nil {
			serverError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, a)
	})
	mux.HandleFunc("POST /accounts/{id}/deposits", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account ID must be a positive integer"})
			return
		}
		var input struct {
			AmountPaise int64 `json:"amountPaise"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil || input.AmountPaise <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must contain a positive integer amountPaise within int64 range"})
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must contain exactly one JSON object"})
			return
		}
		a := account{ID: id}
		// Check the limit and add in the same statement, preventing overflow and lost updates.
		err = db.QueryRowContext(r.Context(), `UPDATE accounts
			SET balance_paise = balance_paise + ?
			WHERE id = ? AND balance_paise <= ?
			RETURNING balance_paise`, input.AmountPaise, id, math.MaxInt64-input.AmountPaise).Scan(&a.BalancePaise)
		if errors.Is(err, sql.ErrNoRows) {
			var exists int
			err = db.QueryRowContext(r.Context(), "SELECT 1 FROM accounts WHERE id = ?", id).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "account not found"})
				return
			}
			if err != nil {
				serverError(w, err)
				return
			}
			writeJSON(w, http.StatusConflict, map[string]string{"error": "deposit would exceed maximum balance"})
			return
		}
		if err != nil {
			serverError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, a)
	})
	mux.HandleFunc("POST /transfers", transferHandler(db))
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("write response: %v", err)
	}
}

func serverError(w http.ResponseWriter, err error) {
	log.Printf("database error: %v", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
}

func main() {
	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" {
		dbPath = "wallet.db"
	}
	addr := "127.0.0.1:8080"
	if port := os.Getenv("PORT"); port != "" {
		addr = "0.0.0.0:" + port
	}
	db, err := openDB(dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	server := &http.Server{
		Addr:              addr,
		Handler:           newHandler(db),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("wallet API listening at http://%s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
