package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func moneyRequest(handler http.Handler, path, body, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func assertKeyCount(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow("SELECT COUNT(*) FROM idempotency_requests").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("stored keys: got %d, want %d", got, want)
	}
}

func TestIdempotencyReplayAndConflict(t *testing.T) {
	db := transferTestDB(t, 10000, 0)
	h := newHandler(db)
	body := `{"fromAccountId":1,"toAccountId":2,"amountPaise":1000}`
	first := moneyRequest(h, "/transfers", body, "transfer-1")
	if first.Code != 200 {
		t.Fatalf("first transfer: %d %s", first.Code, first.Body.String())
	}
	// The same details with a fresh key are a separate intended transfer.
	second := moneyRequest(h, "/transfers", body, "transfer-2")
	if second.Code != 200 {
		t.Fatalf("second intended transfer: %d", second.Code)
	}
	// JSON formatting and field order don't change the identity of an operation.
	retry := moneyRequest(h, "/transfers", ` { "amountPaise":1000, "toAccountId":2, "fromAccountId":1 } `, "transfer-1")
	if retry.Code != first.Code || retry.Body.String() != first.Body.String() {
		t.Fatalf("retry must return the original response, including original balances: %d %s", retry.Code, retry.Body.String())
	}
	for _, tc := range []struct{ path, body string }{
		{"/transfers", `{"fromAccountId":1,"toAccountId":2,"amountPaise":2000}`},
		{"/transfers", `{"fromAccountId":2,"toAccountId":1,"amountPaise":1000}`},
		{"/accounts/1/deposits", `{"amountPaise":1000}`},
	} {
		r := moneyRequest(h, tc.path, tc.body, "transfer-1")
		if r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "different request") {
			t.Fatalf("key reuse should conflict: %d %s", r.Code, r.Body.String())
		}
	}
	assertBalances(t, db, 8000, 2000)
	assertKeyCount(t, db, 2)
}

func TestIdempotencyConcurrentDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		from, to         int64
	}{
		{"transfer", "/transfers", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1000}`, 9000, 1000},
		{"deposit", "/accounts/1/deposits", `{"amountPaise":1000}`, 11000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := transferTestDB(t, 10000, 0)
			h := newHandler(db)
			const n = 20
			start := make(chan struct{})
			responses := make(chan *httptest.ResponseRecorder, n)
			var ready sync.WaitGroup
			ready.Add(n)
			for i := 0; i < n; i++ {
				go func() {
					ready.Done()
					<-start
					responses <- moneyRequest(h, tc.path, tc.body, "same-key")
				}()
			}
			ready.Wait()
			close(start)
			var original string
			for i := 0; i < n; i++ {
				r := <-responses
				if r.Code != http.StatusOK {
					t.Errorf("duplicate %d: %d %s", i, r.Code, r.Body.String())
				}
				if i == 0 {
					original = r.Body.String()
				} else if r.Body.String() != original {
					t.Error("duplicate returned a different response")
				}
			}
			assertBalances(t, db, tc.from, tc.to)
			assertKeyCount(t, db, 1)
		})
	}
}

func TestIdempotencySurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wallet.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
	if _, err := db.Exec("INSERT INTO accounts (id, balance_paise) VALUES (1, 10000), (2, 0)"); err != nil {
		t.Fatal(err)
	}
	h := newHandler(db)
	deposit := moneyRequest(h, "/accounts/1/deposits", `{"amountPaise":2000}`, "deposit-key")
	transfer := moneyRequest(h, "/transfers", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1000}`, "transfer-key")
	if deposit.Code != 200 || transfer.Code != 200 {
		t.Fatal("initial deposit or transfer failed")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	h = newHandler(db)
	for _, tc := range []struct {
		path, body, key string
		original        *httptest.ResponseRecorder
	}{
		{"/accounts/1/deposits", `{"amountPaise":2000}`, "deposit-key", deposit},
		{"/transfers", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1000}`, "transfer-key", transfer},
	} {
		r := moneyRequest(h, tc.path, tc.body, tc.key)
		if r.Code != tc.original.Code || r.Body.String() != tc.original.Body.String() {
			t.Fatalf("replay after reopen: %d %s", r.Code, r.Body.String())
		}
	}
	assertBalances(t, db, 11000, 1000)
	assertKeyCount(t, db, 2)
}

func TestIdempotencyRecordFailureRollsBackMoney(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"transfer", "/transfers", `{"fromAccountId":1,"toAccountId":2,"amountPaise":1000}`},
		{"deposit", "/accounts/1/deposits", `{"amountPaise":1000}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := transferTestDB(t, 10000, 0)
			if _, err := db.Exec(`CREATE TRIGGER reject_idempotency BEFORE INSERT ON idempotency_requests
				BEGIN SELECT RAISE(ABORT, 'simulated record failure'); END`); err != nil {
				t.Fatal(err)
			}
			h := newHandler(db)
			r := moneyRequest(h, tc.path, tc.body, "retry-key")
			if r.Code != 500 {
				t.Fatalf("record failure: %d %s", r.Code, r.Body.String())
			}
			assertBalances(t, db, 10000, 0)
			assertKeyCount(t, db, 0)
			if _, err := db.Exec("DROP TRIGGER reject_idempotency"); err != nil {
				t.Fatal(err)
			}
			if r := moneyRequest(h, tc.path, tc.body, "retry-key"); r.Code != 200 {
				t.Fatalf("retry after recovery: %d %s", r.Code, r.Body.String())
			}
			assertKeyCount(t, db, 1)
		})
	}
}

func TestIdempotencyRefusalDoesNotReserveKey(t *testing.T) {
	db := transferTestDB(t, 0, 0)
	h := newHandler(db)
	body := `{"fromAccountId":1,"toAccountId":2,"amountPaise":1000}`
	if r := moneyRequest(h, "/transfers", body, "retry-key"); r.Code != 409 {
		t.Fatalf("unfunded transfer: %d", r.Code)
	}
	assertKeyCount(t, db, 0)
	if r := moneyRequest(h, "/accounts/1/deposits", `{"amountPaise":1000}`, ""); r.Code != 200 {
		t.Fatal("funding failed")
	}
	if r := moneyRequest(h, "/transfers", body, "retry-key"); r.Code != 200 {
		t.Fatalf("retry after funding: %d %s", r.Code, r.Body.String())
	}
	assertBalances(t, db, 0, 1000)
	assertKeyCount(t, db, 1)
}

func TestInvalidIdempotencyKey(t *testing.T) {
	db := transferTestDB(t, 10000, 0)
	h := newHandler(db)
	for _, keys := range [][]string{{""}, {"has space"}, {strings.Repeat("k", 129)}, {"one", "two"}, {"non-ascii-�"}} {
		r := httptest.NewRequest(http.MethodPost, "/accounts/1/deposits", strings.NewReader(`{"amountPaise":1000}`))
		for _, key := range keys {
			r.Header.Add("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Errorf("keys %q: got status %d, want 400", keys, w.Code)
		}
	}
	assertBalances(t, db, 10000, 0)
	assertKeyCount(t, db, 0)
}
