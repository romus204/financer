package storage

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBackupRoundTripReplacesOnlyThatUser(t *testing.T) {
	s, p := openTemp(t)
	var accID int64
	err := s.Update(1, func(u *User) error {
		a := u.AddAccount("Карта", KindBank, "USD", t0)
		accID = a.ID
		u.AddTransaction(Transaction{Type: TxIncome, AccountID: a.ID, Amount: 500, Category: "c"}, t0)
		u.Salary = &Salary{AccountID: a.ID, Currency: "USD", Amount: 1000, PayDay: 5}
		u.BaseCurrency = "USD"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Update(2, func(u *User) error {
		u.AddAccount("Чужой", KindCash, "RUB", t0)
		return nil
	})

	data, err := s.ExportUser(1)
	if err != nil {
		t.Fatal(err)
	}
	// After the backup the user keeps changing data; the restore must drop these changes.
	_ = s.Update(1, func(u *User) error {
		u.AddTransaction(Transaction{Type: TxExpense, AccountID: accID, Amount: 100}, t0)
		u.AddAccount("Новый", KindCash, "EUR", t0)
		return nil
	})

	u, err := s.ReadBackup(data, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreUser(u); err != nil {
		t.Fatal(err)
	}
	s = reopen(t, s, p)
	s.View(1, func(u *User) {
		if len(u.Accounts) != 1 || len(u.Transactions) != 1 || u.Balance(accID) != 500 ||
			u.BaseCurrency != "USD" || u.Salary == nil || u.Salary.Amount != 1000 {
			t.Errorf("restored user = %+v", u)
		}
	})
	s.View(2, func(u *User) {
		if len(u.Accounts) != 1 || u.Accounts[0].Name != "Чужой" {
			t.Errorf("other user changed: %+v", u.Accounts)
		}
	})
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".backup-*")); len(left) > 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestReadBackupFromAnotherAccount(t *testing.T) {
	s, _ := openTemp(t)
	_ = s.Update(1, func(u *User) error {
		u.AddAccount("Карта", KindBank, "RUB", t0)
		return nil
	})
	data, err := s.ExportUser(1)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.ReadBackup(data, 7)
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != 7 || len(u.Accounts) != 1 {
		t.Errorf("got %+v", u)
	}
}

func TestReadBackupRejectsForeignFiles(t *testing.T) {
	s, p := openTemp(t)
	if _, err := s.ReadBackup([]byte("hello, not a database"), 1); !errors.Is(err, ErrNotBackup) {
		t.Errorf("text file: err = %v", err)
	}
	// The whole multi-user database holds no user with this id and isn't a single-user backup.
	_ = s.Update(1, func(u *User) error { return nil })
	_ = s.Update(2, func(u *User) error { return nil })
	s.Close()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s, _ = openTemp(t)
	if _, err := s.ReadBackup(data, 3); !errors.Is(err, ErrNotBackup) {
		t.Errorf("multi-user database: err = %v", err)
	}
}

func TestReadBackupFromNewerVersion(t *testing.T) {
	s, _ := openTemp(t)
	data, err := s.ExportUser(1)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "newer.db")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 999`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if data, err = os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadBackup(data, 1); !errors.Is(err, ErrNewerSchema) {
		t.Errorf("err = %v", err)
	}
}

func TestReadBackupRejectsViews(t *testing.T) {
	s, _ := openTemp(t)
	data, err := s.ExportUser(1)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "view.db")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	// An endless generator in place of the transactions table.
	if _, err := db.Exec(`DROP TABLE transactions; CREATE VIEW transactions AS
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n)
		SELECT 1 AS user_id, i AS id, 'income' AS type, 1 AS account_id, 1 AS amount, 0 AS to_account_id,
			0 AS to_amount, 0 AS market_to_amount, '' AS category, '' AS note, '' AS created_at FROM n`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if data, err = os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadBackup(data, 1); !errors.Is(err, ErrNotBackup) {
		t.Errorf("err = %v", err)
	}
}
