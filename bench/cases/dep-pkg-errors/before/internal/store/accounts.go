package store

import (
	"context"
	"database/sql"
	"fmt"
)

type Account struct {
	ID      int64
	OwnerID int64
	Balance int64 // cents
}

type Store struct {
	db *sql.DB
}

func New(db *sql.DB) *Store { return &Store{db: db} }

func (s *Store) Account(ctx context.Context, id int64) (*Account, error) {
	var a Account
	err := s.db.QueryRowContext(ctx,
		`SELECT id, owner_id, balance FROM accounts WHERE id = $1`, id,
	).Scan(&a.ID, &a.OwnerID, &a.Balance)
	if err != nil {
		return nil, fmt.Errorf("load account %d: %w", id, err)
	}
	return &a, nil
}
