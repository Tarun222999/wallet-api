package main

import (
	"database/sql"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestConcurrentTransfers(t *testing.T) {
	db := transferTestDB(t, 10000, 0)
	handler := newHandler(db)
	const requests = 20
	start := make(chan struct{})
	statuses := make(chan int, requests)
	var ready sync.WaitGroup
	ready.Add(requests)
	for i := 0; i < requests; i++ {
		go func() {
			ready.Done()
			<-start
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/transfers",
				strings.NewReader(`{"fromAccountId":1,"toAccountId":2,"amountPaise":1000}`)))
			statuses <- response.Code
		}()
	}
	ready.Wait()
	close(start)
	succeeded, refused := 0, 0
	for i := 0; i < requests; i++ {
		switch status := <-statuses; status {
		case http.StatusOK:
			succeeded++
		case http.StatusConflict:
			refused++
		default:
			t.Errorf("unexpected transfer status: %d", status)
		}
	}
	if succeeded != 10 || refused != 10 {
		t.Fatalf("got %d successful and %d refused transfers; want 10 each", succeeded, refused)
	}
	assertBalances(t, db, 0, 10000)
	var total, negative int64
	if err := db.QueryRow("SELECT SUM(balance_paise), SUM(balance_paise < 0) FROM accounts").Scan(&total, &negative); err != nil {
		t.Fatal(err)
	}
	if total != 10000 || negative != 0 {
		t.Fatalf("money conservation failed: total=%d, negative accounts=%d", total, negative)
	}
}

func transferTestDB(t *testing.T, from, to int64) *sql.DB {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "wallet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("INSERT INTO accounts (id, balance_paise) VALUES (1, ?), (2, ?)", from, to); err != nil {
		t.Fatal(err)
	}
	return db
}

func assertBalances(t *testing.T, db *sql.DB, from, to int64) {
	t.Helper()
	for id, want := range map[int64]int64{1: from, 2: to} {
		var got int64
		if err := db.QueryRow("SELECT balance_paise FROM accounts WHERE id = ?", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("account %d balance %d, want %d", id, got, want)
		}
	}
}

func TestTransferSuccessful(t *testing.T) {
	for _, amount := range []int64{3000, 10000} {
		db := transferTestDB(t, 10000, 2000)
		body, err := json.Marshal(transferRequest{FromAccountID: 1, ToAccountID: 2, AmountPaise: amount})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		newHandler(db).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/transfers", strings.NewReader(string(body))))
		if response.Code != http.StatusOK {
			t.Fatalf("got status %d: %s", response.Code, response.Body.String())
		}
		assertBalances(t, db, 10000-amount, 2000+amount)
		var result transferResult
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.From.ID != 1 || result.To.ID != 2 || result.From.BalancePaise != 10000-amount || result.To.BalancePaise != 2000+amount {
			t.Fatalf("unexpected response: %+v", result)
		}
	}
}

func TestTransferRefused(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		toBalance  int64
		status     int
	}{
		{"insufficient funds", `{"fromAccountId":1,"toAccountId":2,"amountPaise":10001}`, 2000, 409},
		{"missing sender", `{"fromAccountId":999,"toAccountId":2,"amountPaise":1}`, 2000, 404},
		{"missing receiver rolls back debit", `{"fromAccountId":1,"toAccountId":999,"amountPaise":100}`, 2000, 404},
		{"receiver overflow rolls back debit", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1}`, math.MaxInt64, 409},
		{"same account", `{"fromAccountId":1,"toAccountId":1,"amountPaise":1}`, 2000, 400},
		{"zero amount", `{"fromAccountId":1,"toAccountId":2,"amountPaise":0}`, 2000, 400},
		{"negative amount", `{"fromAccountId":1,"toAccountId":2,"amountPaise":-1}`, 2000, 400},
		{"fractional amount", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1.5}`, 2000, 400},
		{"out of range", `{"fromAccountId":1,"toAccountId":2,"amountPaise":9223372036854775808}`, 2000, 400},
		{"missing ID", `{"fromAccountId":1,"amountPaise":1}`, 2000, 400},
		{"negative ID", `{"fromAccountId":-1,"toAccountId":2,"amountPaise":1}`, 2000, 400},
		{"extra JSON", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1} {}`, 2000, 400},
		{"malformed JSON", `{`, 2000, 400},
		{"unknown field", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1,"extra":1}`, 2000, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := transferTestDB(t, 10000, tc.toBalance)
			response := httptest.NewRecorder()
			newHandler(db).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/transfers", strings.NewReader(tc.body)))
			if response.Code != tc.status {
				t.Fatalf("got status %d, want %d: %s", response.Code, tc.status, response.Body.String())
			}
			assertBalances(t, db, 10000, tc.toBalance)
		})
	}
}

func TestTransferRollsBackOnCreditFailure(t *testing.T) {
	db := transferTestDB(t, 10000, 2000)
	// Force an unexpected database error after the sender has been debited.
	if _, err := db.Exec(`CREATE TRIGGER reject_credit BEFORE UPDATE ON accounts
		WHEN NEW.id = 2 BEGIN SELECT RAISE(ABORT, 'simulated credit failure'); END`); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	newHandler(db).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/transfers",
		strings.NewReader(`{"fromAccountId":1,"toAccountId":2,"amountPaise":3000}`)))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("got status %d: %s", response.Code, response.Body.String())
	}
	assertBalances(t, db, 10000, 2000)
}
