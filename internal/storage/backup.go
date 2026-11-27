package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A backup is a standalone SQLite file with the regular schema holding the data of a
// single user. A backup made by an older version of the bot is migrated on restore.

// ErrNotBackup means the file is not an SQLite database or holds no usable data.
var ErrNotBackup = errors.New("файл не является резервной копией")

const sqliteHeader = "SQLite format 3\x00"

// ExportUser writes the user's data into a standalone SQLite file and returns its contents.
func (s *Store) ExportUser(id int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.user(id)

	path, cleanup, err := s.tempFile("export")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	db, err := openDB(path, "")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := migrate(db); err != nil {
		return nil, fmt.Errorf("создание копии: %w", err)
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() // no-op after Commit
	if err := persist(ctx, tx, u, nil); err != nil {
		return nil, fmt.Errorf("создание копии: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Close before reading so that everything is flushed to the main file.
	if err := db.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// ReadBackup parses a backup and returns the user from it, assigned to id. The file
// may come from another Telegram account if it holds a single user; otherwise the user
// with the same id is taken. The store itself is not changed.
func (s *Store) ReadBackup(data []byte, id int64) (*User, error) {
	if !bytes.HasPrefix(data, []byte(sqliteHeader)) {
		return nil, ErrNotBackup
	}
	path, cleanup, err := s.tempFile("restore")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, err
	}
	// The file comes from outside: don't let its schema (views, triggers) run functions.
	db, err := openDB(path, "&_pragma=trusted_schema(0)")
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var check string
	if err := db.QueryRow(`PRAGMA integrity_check(1)`).Scan(&check); err != nil || check != "ok" {
		return nil, ErrNotBackup
	}
	if err := checkSchema(db); err != nil {
		return nil, err
	}
	if err := migrate(db); err != nil {
		if errors.Is(err, ErrNewerSchema) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrNotBackup, err)
	}
	users, err := loadUsers(context.Background(), db, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotBackup, err)
	}
	u, ok := users[id]
	if !ok && len(users) == 1 {
		for _, only := range users {
			u, ok = only, true
		}
	}
	if !ok {
		return nil, ErrNotBackup
	}
	u.ID = id
	// NextID must stay above all IDs, otherwise new records would collide with old ones.
	for _, a := range u.Accounts {
		u.NextID = max(u.NextID, a.ID+1)
	}
	for _, t := range u.Transactions {
		u.NextID = max(u.NextID, t.ID+1)
	}
	for _, v := range u.Vacations {
		u.NextID = max(u.NextID, v.ID+1)
	}
	for _, e := range u.PlannedExpenses {
		u.NextID = max(u.NextID, e.ID+1)
	}
	return u, nil
}

// backupObjects are the only schema objects a backup may contain. A view or trigger
// in place of a table could make reading the file arbitrarily slow.
var backupObjects = map[string]string{
	"users": "table", "categories": "table", "accounts": "table", "transactions": "table",
	"salaries": "table", "vacations": "table", "planned_expenses": "table",
	"transactions_by_time": "index",
}

func checkSchema(db *sql.DB) error {
	rows, err := db.Query(`SELECT type, name FROM sqlite_schema`)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotBackup, err)
	}
	defer rows.Close()
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			return fmt.Errorf("%w: %v", ErrNotBackup, err)
		}
		if backupObjects[name] != typ && !(typ == "index" && strings.HasPrefix(name, "sqlite_autoindex_")) {
			return fmt.Errorf("%w: лишний объект схемы %s %q", ErrNotBackup, typ, name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%w: %v", ErrNotBackup, err)
	}
	return nil
}

// RestoreUser replaces all data of u.ID with u in a single transaction.
func (s *Store) RestoreUser(u *User) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		// Everything else is removed by ON DELETE CASCADE.
		if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, u.ID); err != nil {
			return err
		}
		return persist(ctx, tx, u, nil)
	})
	if err != nil {
		return fmt.Errorf("восстановление: %w", err)
	}
	s.users[u.ID] = u
	return nil
}

// removeTempFiles deletes temporary backup files left by a crash.
func removeTempFiles(dir string) {
	left, _ := filepath.Glob(filepath.Join(dir, ".backup-*"))
	for _, f := range left {
		os.Remove(f)
	}
}

// tempFile reserves a file name in the data directory; cleanup removes the file
// together with the journal files SQLite may create next to it.
func (s *Store) tempFile(kind string) (path string, cleanup func(), err error) {
	f, err := os.CreateTemp(s.dir, ".backup-"+kind+"-*.db")
	if err != nil {
		return "", nil, fmt.Errorf("временный файл: %w", err)
	}
	path = f.Name()
	f.Close()
	return path, func() {
		for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
			os.Remove(path + suffix)
		}
	}, nil
}
