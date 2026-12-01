package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wallet.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	response := httptest.NewRecorder()
	newHandler(db).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/accounts", nil))
	if response.Code != http.StatusCreated {
		t.Fatalf("create: status %d, body %s", response.Code, response.Body.String())
	}
	var created account
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID <= 0 || created.BalancePaise != 0 {
		t.Fatalf("unexpected account: %+v", created)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	read := httptest.NewRecorder()
	newHandler(db).ServeHTTP(read, httptest.NewRequest(http.MethodGet, response.Header().Get("Location"), nil))
	if read.Code != http.StatusOK {
		t.Fatalf("read after reopen: status %d, body %s", read.Code, read.Body.String())
	}
	var persisted account
	if err := json.Unmarshal(read.Body.Bytes(), &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted != created {
		t.Fatalf("got %+v, want %+v", persisted, created)
	}
	if _, err := db.Exec("UPDATE accounts SET balance_paise = -1 WHERE id = ?", created.ID); err == nil {
		t.Fatal("database accepted a negative balance")
	}
}

func TestDeposits(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "wallet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO accounts (id, balance_paise) VALUES (1, 100)"); err != nil {
		t.Fatal(err)
	}
	handler := newHandler(db)
	for _, tc := range []struct {
		name, id, body string
		status         int
		balance        int64
	}{
		{"deposit", "1", `{"amountPaise":10000}`, 200, 10100},
		{"second deposit adds", "1", `{"amountPaise":50}`, 200, 10150},
		{"zero", "1", `{"amountPaise":0}`, 400, 10150},
		{"negative", "1", `{"amountPaise":-1}`, 400, 10150},
		{"fraction", "1", `{"amountPaise":1.5}`, 400, 10150},
		{"string", "1", `{"amountPaise":"100"}`, 400, 10150},
		{"out of range", "1", `{"amountPaise":9223372036854775808}`, 400, 10150},
		{"balance overflow", "1", `{"amountPaise":9223372036854775807}`, 409, 10150},
		{"missing amount", "1", `{}`, 400, 10150},
		{"null", "1", `null`, 400, 10150},
		{"empty", "1", ``, 400, 10150},
		{"malformed", "1", `{"amountPaise":`, 400, 10150},
		{"unknown field", "1", `{"amountPaise":1,"extra":2}`, 400, 10150},
		{"extra object", "1", `{"amountPaise":1} {}`, 400, 10150},
		{"oversized", "1", `{"amountPaise":1}` + strings.Repeat(" ", 1024), 400, 10150},
		{"invalid ID", "abc", `{"amountPaise":1}`, 400, 10150},
		{"missing account", "999", `{"amountPaise":1}`, 404, 10150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/accounts/"+tc.id+"/deposits", strings.NewReader(tc.body)))
			if response.Code != tc.status {
				t.Fatalf("got status %d, want %d: %s", response.Code, tc.status, response.Body.String())
			}
			var balance int64
			if err := db.QueryRow("SELECT balance_paise FROM accounts WHERE id = 1").Scan(&balance); err != nil {
				t.Fatal(err)
			}
			if balance != tc.balance {
				t.Fatalf("stored balance %d, want %d", balance, tc.balance)
			}
			if tc.status == http.StatusOK {
				var result account
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if result.ID != 1 || result.BalancePaise != balance {
					t.Fatalf("unexpected response: %+v", result)
				}
			}
		})
	}
	if _, err := db.Exec("UPDATE accounts SET balance_paise = ? WHERE id = 1", int64(math.MaxInt64-1)); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/accounts/1/deposits", strings.NewReader(`{"amountPaise":1}`)))
	var result account
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if response.Code != 200 || result.BalancePaise != math.MaxInt64 {
		t.Fatalf("deposit up to maximum failed: %d %s", response.Code, response.Body.String())
	}
}

func TestBalanceErrors(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "wallet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := newHandler(db)
	for _, tc := range []struct {
		id     string
		status int
	}{{"abc", 400}, {"0", 400}, {"-1", 400}, {"999", 404}} {
		t.Run(tc.id, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/accounts/"+tc.id+"/balance", nil))
			if response.Code != tc.status {
				t.Fatalf("got status %d, want %d", response.Code, tc.status)
			}
		})
	}
}

func TestHealth(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "wallet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := newHandler(db)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("healthy database: status %d, body %s", response.Code, response.Body.String())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed database: status %d, want 503", response.Code)
	}
}
