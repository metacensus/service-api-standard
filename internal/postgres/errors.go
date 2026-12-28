package postgres

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/puddle/v2"
	"github.com/metacensus/library-api/go/store"
)

// driverKind is the Postgres driver's table: the store.Kind a pgx error
// names, or "" for none. store.Wrap holds the rules every backend shares.
func driverKind(err error) store.Kind {
	if errors.Is(err, pgx.ErrNoRows) {
		return store.NotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch c := pgErr.Code; {
		case c == "23505": // unique_violation
			return store.AlreadyExists
		case c == "23503", c == "22P05": // foreign_key_violation; \u0000 in a jsonb string
			return store.InvalidContent
		case c == "40001", c == "40P01", // serialization_failure, deadlock_detected
			strings.HasPrefix(c, "08"),  // connection exception
			strings.HasPrefix(c, "57P"): // shutdown, crash, cannot connect now
			return store.Unavailable
		}
		return ""
	}
	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) || errors.Is(err, puddle.ErrClosedPool) {
		return store.Unavailable
	}
	return ""
}

// fail classifies a driver error from op through store.Wrap: a refusal raised
// here passes through as it is, and any other error carries op for logs.
func fail(op string, err error) error {
	return store.Wrap(op, err, driverKind)
}

// kindOf is the store.Kind fail gives err; "" means the error is not one the
// contract names.
func kindOf(err error) store.Kind {
	return store.KindOf(fail("", err))
}
