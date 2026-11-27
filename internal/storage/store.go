// Package storage keeps user data in SQLite.
//
// All users are loaded into memory on open (the bot is personal and the data is small),
// so reads never hit the database. Every change is written in a single SQL
// transaction: settings, categories, accounts, salary, vacations and planned expenses
// are rewritten in full (there are only a few of them), while transactions are written
// as additions and deletions only.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, no CGO
)

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id                 INTEGER PRIMARY KEY,
	base_currency      TEXT    NOT NULL,
	default_account_id INTEGER NOT NULL DEFAULT 0,
	next_id            INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS categories (
	user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	type     TEXT    NOT NULL,
	position INTEGER NOT NULL,
	name     TEXT    NOT NULL,
	PRIMARY KEY (user_id, type, position)
);
CREATE TABLE IF NOT EXISTS accounts (
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	id         INTEGER NOT NULL,
	name       TEXT    NOT NULL,
	kind       TEXT    NOT NULL,
	currency   TEXT    NOT NULL,
	archived   INTEGER NOT NULL DEFAULT 0,
	created_at TEXT    NOT NULL,
	PRIMARY KEY (user_id, id)
);
CREATE TABLE IF NOT EXISTS transactions (
	user_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	id            INTEGER NOT NULL,
	type          TEXT    NOT NULL,
	account_id    INTEGER NOT NULL,
	amount        INTEGER NOT NULL,
	to_account_id INTEGER NOT NULL DEFAULT 0,
	to_amount     INTEGER NOT NULL DEFAULT 0,
	category      TEXT    NOT NULL DEFAULT '',
	note          TEXT    NOT NULL DEFAULT '',
	created_at    TEXT    NOT NULL,
	PRIMARY KEY (user_id, id)
);
CREATE INDEX IF NOT EXISTS transactions_by_time ON transactions (user_id, created_at);
`

// migrations[i] upgrades the schema from version i to i+1 (PRAGMA user_version).
// New migrations are appended to the end.
var migrations = []string{
	schema,
	`
ALTER TABLE accounts ADD COLUMN credit_limit   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN payment_amount INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN payment_day    INTEGER NOT NULL DEFAULT 0;
`,
	`
ALTER TABLE accounts ADD COLUMN repay_by        TEXT    NOT NULL DEFAULT '';
ALTER TABLE accounts ADD COLUMN min_payment     INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN min_payment_due TEXT    NOT NULL DEFAULT '';
ALTER TABLE accounts ADD COLUMN statement_at    TEXT    NOT NULL DEFAULT '';
-- Credit cards used to keep the minimum payment as a monthly payment.
UPDATE accounts SET
	min_payment    = payment_amount,
	statement_at   = strftime('%Y-%m-%dT%H:%M:%f', 'now') || '000000Z',
	payment_amount = 0,
	payment_day    = 0
WHERE kind = 'credit' AND payment_amount > 0;
UPDATE accounts SET payment_day = 0 WHERE kind = 'credit';
`,
	`ALTER TABLE transactions ADD COLUMN market_to_amount INTEGER NOT NULL DEFAULT 0;`,
	`
CREATE TABLE salaries (
	user_id     INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	account_id  INTEGER NOT NULL,
	currency    TEXT    NOT NULL,
	amount      INTEGER NOT NULL,
	advance_day INTEGER NOT NULL DEFAULT 0,
	pay_day     INTEGER NOT NULL
);
CREATE TABLE vacations (
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	id         INTEGER NOT NULL,
	start_date TEXT    NOT NULL,
	end_date   TEXT    NOT NULL,
	PRIMARY KEY (user_id, id)
);
`,
	`
CREATE TABLE planned_expenses (
	user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	id       INTEGER NOT NULL,
	name     TEXT    NOT NULL,
	amount   INTEGER NOT NULL,
	currency TEXT    NOT NULL,
	day      INTEGER NOT NULL DEFAULT 0,
	date     TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (user_id, id)
);
`,
}

// schemaVersion is the current schema version.
var schemaVersion = len(migrations)

// timeLayout is fixed-width so that strings sort the same way as the times.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

// dateLayout is used for calendar dates.
const dateLayout = "2006-01-02"

// formatOpt formats an optional time; the zero time is stored as an empty string.
func formatOpt(t time.Time, layout string) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(layout)
}

func parseOpt(s, layout string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(layout, s)
}

type Store struct {
	mu    sync.Mutex
	db    *sql.DB
	dir   string // data directory, also used for temporary backup files
	users map[int64]*User
}

func Open(path string) (*Store, error) {
	if strings.ContainsAny(path, "?#%") {
		return nil, fmt.Errorf("путь к базе не должен содержать символы ?, # или %%: %s", path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("создание каталога данных: %w", err)
	}
	if dir != "." {
		_ = os.Chmod(dir, 0o700) // MkdirAll doesn't change permissions of an existing directory
	}
	db, err := openDB(path, "&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("инициализация базы %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	removeTempFiles(dir)

	users, err := loadUsers(context.Background(), db, 0)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, dir: dir, users: users}, nil
}

// openDB opens an SQLite file; pragmas are extra DSN parameters starting with "&".
func openDB(path, pragmas string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"+pragmas)
	if err != nil {
		return nil, fmt.Errorf("открытие базы: %w", err)
	}
	// A single connection: writes are sequential anyway, and pragmas apply per connection.
	db.SetMaxOpenConns(1)
	return db, nil
}

// ErrNewerSchema means the database was created by a newer version of the bot.
var ErrNewerSchema = errors.New("база создана более новой версией бота")

func migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > schemaVersion {
		return fmt.Errorf("%w (схема %d, поддерживается %d)", ErrNewerSchema, version, schemaVersion)
	}
	for v := version; v < schemaVersion; v++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("миграция %d → %d: %w", v, v+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", v+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) user(id int64) *User {
	u, ok := s.users[id]
	if !ok {
		u = newUser(id)
		s.users[id] = u
	}
	return u
}

// View gives read-only access to a user's data.
// Pointers obtained in fn must not be used after it returns.
func (s *Store) View(id int64, fn func(u *User)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.user(id))
}

// Update modifies a user's data and saves it. If fn returns an error or the
// database write fails, the in-memory state is reloaded from the database.
func (s *Store) Update(id int64, fn func(u *User) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.user(id)
	before := make(map[int64]bool, len(u.Transactions))
	for _, t := range u.Transactions {
		before[t.ID] = true
	}
	ctx := context.Background()
	if err := fn(u); err != nil {
		s.reload(ctx, id)
		return err
	}
	if err := s.inTx(ctx, func(tx *sql.Tx) error { return persist(ctx, tx, u, before) }); err != nil {
		s.reload(ctx, id)
		return fmt.Errorf("сохранение: %w", err)
	}
	return nil
}

func (s *Store) reload(ctx context.Context, id int64) {
	users, err := loadUsers(ctx, s.db, id)
	if err != nil {
		slog.Error("не удалось перечитать пользователя из базы", "user", id, "err", err)
		return
	}
	if u, ok := users[id]; ok {
		s.users[id] = u
	} else {
		delete(s.users, id)
	}
}

func (s *Store) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// persist writes the user. before holds the IDs of transactions already in the database.
func persist(ctx context.Context, tx *sql.Tx, u *User, before map[int64]bool) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO users (id, base_currency, default_account_id, next_id) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			base_currency = excluded.base_currency,
			default_account_id = excluded.default_account_id,
			next_id = excluded.next_id`,
		u.ID, u.BaseCurrency, u.DefaultAccountID, u.NextID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM categories WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	for _, typ := range []TxType{TxExpense, TxIncome} {
		for i, name := range u.Categories(typ) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO categories (user_id, type, position, name) VALUES (?, ?, ?, ?)`,
				u.ID, string(typ), i, name); err != nil {
				return err
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	for _, a := range u.Accounts {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO accounts (user_id, id, name, kind, currency, archived, created_at, credit_limit, payment_amount, payment_day,
				repay_by, min_payment, min_payment_due, statement_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			u.ID, a.ID, a.Name, string(a.Kind), a.Currency, a.Archived, a.CreatedAt.UTC().Format(timeLayout),
			a.CreditLimit, a.PaymentAmount, a.PaymentDay,
			formatOpt(a.RepayBy, dateLayout), a.MinPayment, formatOpt(a.MinPaymentDue, dateLayout), formatOpt(a.StatementAt, timeLayout)); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM salaries WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	if sal := u.Salary; sal != nil {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO salaries (user_id, account_id, currency, amount, advance_day, pay_day) VALUES (?, ?, ?, ?, ?, ?)`,
			u.ID, sal.AccountID, sal.Currency, sal.Amount, sal.AdvanceDay, sal.PayDay); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vacations WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	for _, v := range u.Vacations {
		if _, err := tx.ExecContext(ctx, `INSERT INTO vacations (user_id, id, start_date, end_date) VALUES (?, ?, ?, ?)`,
			u.ID, v.ID, v.Start.UTC().Format(dateLayout), v.End.UTC().Format(dateLayout)); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM planned_expenses WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	for _, e := range u.PlannedExpenses {
		if _, err := tx.ExecContext(ctx, `INSERT INTO planned_expenses (user_id, id, name, amount, currency, day, date) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			u.ID, e.ID, e.Name, e.Amount, e.Currency, e.Day, formatOpt(e.Date, dateLayout)); err != nil {
			return err
		}
	}

	// Transactions are never edited, so inserting new ones and deleting removed ones is enough.
	insert, err := tx.PrepareContext(ctx, `
		INSERT INTO transactions (user_id, id, type, account_id, amount, to_account_id, to_amount, market_to_amount, category, note, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insert.Close()
	current := make(map[int64]bool, len(u.Transactions))
	for _, t := range u.Transactions {
		current[t.ID] = true
		if before[t.ID] {
			continue
		}
		if _, err := insert.ExecContext(ctx, u.ID, t.ID, string(t.Type), t.AccountID, t.Amount,
			t.ToAccountID, t.ToAmount, t.MarketToAmount, t.Category, t.Note, t.CreatedAt.UTC().Format(timeLayout)); err != nil {
			return err
		}
	}
	for id := range before {
		if !current[id] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM transactions WHERE user_id = ? AND id = ?`, u.ID, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// loadUsers reads users from the database; onlyID == 0 means all of them.
func loadUsers(ctx context.Context, db *sql.DB, onlyID int64) (map[int64]*User, error) {
	users := map[int64]*User{}

	err := query(ctx, db, `SELECT id, base_currency, default_account_id, next_id FROM users WHERE (? = 0 OR id = ?)`,
		onlyID, func(rows *sql.Rows) error {
			u := &User{}
			if err := rows.Scan(&u.ID, &u.BaseCurrency, &u.DefaultAccountID, &u.NextID); err != nil {
				return err
			}
			users[u.ID] = u
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("чтение пользователей: %w", err)
	}

	err = query(ctx, db, `SELECT user_id, type, name FROM categories WHERE (? = 0 OR user_id = ?) ORDER BY user_id, type, position`,
		onlyID, func(rows *sql.Rows) error {
			var uid int64
			var typ, name string
			if err := rows.Scan(&uid, &typ, &name); err != nil {
				return err
			}
			if u := users[uid]; u != nil {
				t := TxType(typ)
				u.SetCategories(t, append(u.Categories(t), name))
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("чтение категорий: %w", err)
	}

	err = query(ctx, db, `
		SELECT user_id, id, name, kind, currency, archived, created_at, credit_limit, payment_amount, payment_day,
			repay_by, min_payment, min_payment_due, statement_at
		FROM accounts WHERE (? = 0 OR user_id = ?) ORDER BY user_id, id`,
		onlyID, func(rows *sql.Rows) error {
			var uid int64
			var created, repayBy, minDue, statementAt string
			a := &Account{}
			if err := rows.Scan(&uid, &a.ID, &a.Name, &a.Kind, &a.Currency, &a.Archived, &created,
				&a.CreditLimit, &a.PaymentAmount, &a.PaymentDay, &repayBy, &a.MinPayment, &minDue, &statementAt); err != nil {
				return err
			}
			var err error
			if a.CreatedAt, err = time.Parse(timeLayout, created); err != nil {
				return err
			}
			if a.RepayBy, err = parseOpt(repayBy, dateLayout); err != nil {
				return err
			}
			if a.MinPaymentDue, err = parseOpt(minDue, dateLayout); err != nil {
				return err
			}
			if a.StatementAt, err = parseOpt(statementAt, timeLayout); err != nil {
				return err
			}
			if u := users[uid]; u != nil {
				u.Accounts = append(u.Accounts, a)
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("чтение счетов: %w", err)
	}

	err = query(ctx, db, `
		SELECT user_id, account_id, currency, amount, advance_day, pay_day
		FROM salaries WHERE (? = 0 OR user_id = ?)`,
		onlyID, func(rows *sql.Rows) error {
			var uid int64
			sal := &Salary{}
			if err := rows.Scan(&uid, &sal.AccountID, &sal.Currency, &sal.Amount, &sal.AdvanceDay, &sal.PayDay); err != nil {
				return err
			}
			if u := users[uid]; u != nil {
				u.Salary = sal
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("чтение зарплаты: %w", err)
	}

	err = query(ctx, db, `
		SELECT user_id, id, start_date, end_date
		FROM vacations WHERE (? = 0 OR user_id = ?) ORDER BY user_id, start_date, id`,
		onlyID, func(rows *sql.Rows) error {
			var uid int64
			var start, end string
			v := Vacation{}
			if err := rows.Scan(&uid, &v.ID, &start, &end); err != nil {
				return err
			}
			var err error
			if v.Start, err = time.Parse(dateLayout, start); err != nil {
				return err
			}
			if v.End, err = time.Parse(dateLayout, end); err != nil {
				return err
			}
			if u := users[uid]; u != nil {
				u.Vacations = append(u.Vacations, v)
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("чтение отпусков: %w", err)
	}

	err = query(ctx, db, `
		SELECT user_id, id, name, amount, currency, day, date
		FROM planned_expenses WHERE (? = 0 OR user_id = ?) ORDER BY user_id, id`,
		onlyID, func(rows *sql.Rows) error {
			var uid int64
			var date string
			e := PlannedExpense{}
			if err := rows.Scan(&uid, &e.ID, &e.Name, &e.Amount, &e.Currency, &e.Day, &date); err != nil {
				return err
			}
			var err error
			if e.Date, err = parseOpt(date, dateLayout); err != nil {
				return err
			}
			if u := users[uid]; u != nil {
				u.PlannedExpenses = append(u.PlannedExpenses, e)
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("чтение плановых расходов: %w", err)
	}

	err = query(ctx, db, `
		SELECT user_id, id, type, account_id, amount, to_account_id, to_amount, market_to_amount, category, note, created_at
		FROM transactions WHERE (? = 0 OR user_id = ?) ORDER BY user_id, id`,
		onlyID, func(rows *sql.Rows) error {
			var uid int64
			var created string
			t := &Transaction{}
			if err := rows.Scan(&uid, &t.ID, &t.Type, &t.AccountID, &t.Amount, &t.ToAccountID, &t.ToAmount,
				&t.MarketToAmount, &t.Category, &t.Note, &created); err != nil {
				return err
			}
			var err error
			if t.CreatedAt, err = time.Parse(timeLayout, created); err != nil {
				return err
			}
			if u := users[uid]; u != nil {
				u.Transactions = append(u.Transactions, t)
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("чтение операций: %w", err)
	}
	return users, nil
}

func query(ctx context.Context, db *sql.DB, q string, id int64, scan func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, q, id, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
