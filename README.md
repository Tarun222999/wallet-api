# Wallet API

A small Go + SQLite wallet API supporting account creation, deposits, transfers, and balance lookup. Amounts are integer paise.

## Run locally

Requires Go 1.25.3 or later and a C compiler on PATH (the SQLite driver uses CGO). On Windows, enable CGO if needed with `$env:CGO_ENABLED='1'` in PowerShell.

```sh
go run .
```

The API listens at `http://127.0.0.1:8080`. It creates `wallet.db` in the current directory; keep that file to preserve accounts across restarts.

```sh
curl -X POST http://127.0.0.1:8080/accounts
curl http://127.0.0.1:8080/accounts/1/balance
curl -X POST http://127.0.0.1:8080/accounts/1/deposits -H 'Content-Type: application/json' -d '{"amountPaise":10000}'
curl -X POST http://127.0.0.1:8080/accounts
curl -X POST http://127.0.0.1:8080/transfers -H 'Content-Type: application/json' -d '{"fromAccountId":1,"toAccountId":2,"amountPaise":3000}'
```

In Windows PowerShell, use `curl.exe` for these examples. New accounts return HTTP 201 and `{"id":1,"balancePaise":0}`. A missing account returns 404; a malformed ID returns 400.

Balances use integer paise (`int64` in Go). SQLite also enforces integer, nonnegative balances. Queries use parameters. One database connection keeps local operation simple and serializes database access within this process. Transfers use an explicit transaction to make debit and credit atomic. There is no ORM or separate database server.

Deposits return HTTP 200 with the account ID and updated balance. The body must contain one JSON object with a positive integer `amountPaise` (10000 paise = 100 rupees). Invalid input returns 400, a missing account returns 404, and a deposit exceeding the maximum balance of 9223372036854775807 paise returns 409. A single guarded SQL update adds to the stored balance and returns the result; failed validation or overflow leaves it unchanged. Send an optional Idempotency-Key header to make deposit retries safe; without a key, each request applies another deposit.

`POST /transfers` accepts `fromAccountId`, `toAccountId`, and `amountPaise` as positive integers. The accounts must be distinct. It returns HTTP 200 with `from` and `to` account objects containing their balances at commit. Invalid input returns 400, a missing account returns 404, and insufficient funds or receiver balance overflow returns 409. If more than one rule fails, the first detected error is returned.

A transfer starts a transaction, conditionally debits the sender only if funds are sufficient, then conditionally credits the receiver only if the balance fits in int64. Every statement uses the transaction. A failed step rolls back the debit; success is returned only after commit. This avoids a separate balance-read/check/write race. Persistence survives a normal restart when using the same database file and working directory.

This assessment API has no authentication and binds to localhost by default. Setting PORT binds it to all interfaces for hosting. Send an optional Idempotency-Key header for safe transfer retries; without a key, retrying a successful transfer moves money again. It is intended for local review, not production financial use.

## Checks

Import `wallet-api.postman_collection.json` into Postman. Start the server and run the collection in order with Collection Runner. `baseUrl` defaults to `http://127.0.0.1:8080`; account IDs are captured automatically. Each run creates new accounts, deposits 10000 paise, transfers 3000, attempts an insufficient-funds transfer, and checks both balances remain unchanged after refusal. Alternatively, use the individual requests in that same order.

```sh
go test ./...
go vet ./...
```

Tests exercise HTTP handlers directly against temporary SQLite files. They cover account creation, persistence after reopening, deposits, validation, successful transfers (including spending the entire balance), refused transfers with unchanged balances, receiver overflow, and rollback on a simulated database failure after debit. The concurrent-transfer test launches 20 simultaneous requests to transfer 1000 paise from a sender holding 10000 paise. It checks exactly 10 successes and 10 refusals, final balances, no negative balances, and conservation of total money. Database operations are serialized through the single connection; this test covers simultaneous requests within one service instance. Idempotency tests cover replay, conflicting key reuse, simultaneous duplicate deposits and transfers, persistence after reopening, key validation, refusals, and atomic rollback when saving the idempotency record fails.

## Idempotency

Both deposit and transfer endpoints accept an optional `Idempotency-Key` header. Generate a UUID once for each intended operation and reuse it for retries:

```sh
curl -X POST http://127.0.0.1:8080/transfers -H 'Content-Type: application/json' -H 'Idempotency-Key: 9e53271c-71cb-4d38-870e-39adb2b93b84' -d '{"fromAccountId":1,"toAccountId":2,"amountPaise":3000}'
```

- A new key executes the operation and saves the successful HTTP status and exact JSON response in `idempotency_requests`, in the same SQLite transaction as the balances.
- The same key with the same operation and inputs returns the original saved response, even if balances have since changed. JSON whitespace and field order do not matter.
- The same key with different inputs, another account, or a different operation returns 409 without moving money. Keys are global across deposit and transfer endpoints in this unauthenticated demo.
- A different key represents a new intended operation, even if the inputs are identical.
- Keys must be a single header value of 1 to 128 visible ASCII characters without spaces; UUIDs are recommended. A supplied empty or invalid key returns 400. Omitting the header preserves the original behavior.
- Only successful operations reserve keys. Invalid, refused, or failed requests roll back and can be retried with the same key after recovery. A database error while saving a key also rolls back the money changes.
- Keys survive restarts in the same database file and have no automatic expiry. Account creation does not support idempotency. A production system should scope keys to authenticated callers and define a retention policy.

## Deploy to Railway

The Dockerfile builds the CGO SQLite driver using Go and GCC, then packages the binary in a small Debian runtime. Railway reads `railway.json` and uses `/health` for its deployment health check.

1. Create a Railway project from this GitHub repository.
2. Attach a persistent volume to the API service at `/data` **before the first deployment**.
3. Set `DB_PATH=/data/wallet.db`. The Docker image already provides this default. Railway supplies `PORT`; when present, the app listens on `0.0.0.0:$PORT`.
4. Keep the service at **one replica**. This implementation serializes SQLite access within one process and is intended for a single service instance.
5. Deploy, then generate a public domain in Railway's service networking settings.
6. Check `GET /health`, then set the Postman collection's `baseUrl` to the HTTPS domain and run the collection in order.

The volume is essential: files in the container's ordinary filesystem do not provide durable storage across deployments. Initialize the database during app startup, when the volume is mounted. The deployment configuration does not create the volume or public domain for you.

For a local Docker check:

```sh
docker build -t wallet-api .
docker run --rm -p 8080:8080 -v wallet-data:/data wallet-api
```

Use only demo data on the public assessment endpoint: the API has no authentication. All three optional stretches are implemented: persistent idempotency, concurrent-transfer testing, and restart persistence.

GitHub Actions runs `go test -race -timeout 60s ./...` and `go vet ./...` on pushes and pull requests.
