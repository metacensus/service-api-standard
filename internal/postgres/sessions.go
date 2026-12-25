package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/auth"
)

// Sessions is auth.AccountSessions over Postgres. Only the SHA-256 of each token is
// stored, so a database or backup leak yields no bearer token. Every expiry is
// compared against the injected clock, never the database's.
type Sessions struct {
	pool       *pgxpool.Pool
	now        func() time.Time
	accessTTL  time.Duration
	refreshTTL time.Duration
}

var _ auth.AccountSessions = (*Sessions)(nil)

// SessionsConfig tunes Sessions; each zero field takes auth.MemoryConfig's default.
type SessionsConfig struct {
	Now        func() time.Time
	AccessTTL  time.Duration
	RefreshTTL time.Duration
}

// NewSessions returns a Sessions over pool; Migrate must already have run.
func NewSessions(pool *pgxpool.Pool, cfg SessionsConfig) *Sessions {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.AccessTTL == 0 {
		cfg.AccessTTL = auth.DefaultAccessTTL
	}
	if cfg.RefreshTTL == 0 {
		cfg.RefreshTTL = auth.DefaultRefreshTTL
	}
	return &Sessions{pool: pool, now: cfg.Now, accessTTL: cfg.AccessTTL, refreshTTL: cfg.RefreshTTL}
}

// pruneBatch bounds the expired rows one Issue deletes.
const pruneBatch = 100

// Issue opens a lineage and mints its first pair, deleting up to pruneBatch
// expired rows in the same transaction: the table's only cleanup. SKIP LOCKED
// keeps a login from waiting on, or deadlocking with, a Revoke or Refresh
// holding the same rows; what it skips the next Issue takes.
func (s *Sessions) Issue(ctx context.Context, callerID string) (auth.Tokens, error) {
	const op = "Issue"
	if callerID == "" {
		return auth.Tokens{}, errors.New("auth: cannot issue tokens for an empty callerID")
	}
	session, err := randomToken()
	if err != nil {
		return auth.Tokens{}, err
	}
	var t auth.Tokens
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM session_tokens WHERE hash IN
			(SELECT hash FROM session_tokens WHERE expires_at <= $1 LIMIT $2 FOR UPDATE SKIP LOCKED)`, s.now(), pruneBatch); err != nil {
			return err
		}
		t, err = s.mint(ctx, tx, callerID, session)
		return err
	})
	return t, fail(op, err)
}

func (s *Sessions) Resolve(ctx context.Context, access string) (string, error) {
	var caller string
	var expires time.Time
	err := s.pool.QueryRow(ctx, `SELECT caller_id, expires_at FROM session_tokens WHERE hash = $1 AND kind = 'access'`, digest(access)).
		Scan(&caller, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errors.New("auth: access token not found")
	}
	if err != nil {
		return "", fail("Resolve", err)
	}
	if !s.now().Before(expires) {
		return "", errors.New("auth: access token expired")
	}
	return caller, nil
}

// Refresh deletes the refresh token and mints its successor in one
// transaction, so a token rotates at most once; an expired one is consumed and
// refused. It takes the caller's lock before the delete, so a RevokeCaller
// either waits for the successor and drops it, or drops the token first.
func (s *Sessions) Refresh(ctx context.Context, refresh string) (string, auth.Tokens, error) {
	const op = "Refresh"
	var caller string
	var t auth.Tokens
	var refused error
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var session string
		var expires time.Time
		err := tx.QueryRow(ctx, `SELECT caller_id FROM session_tokens WHERE hash = $1 AND kind = 'refresh'`, digest(refresh)).Scan(&caller)
		if err == nil {
			err = lockCaller(ctx, tx, caller)
		}
		if err == nil {
			err = tx.QueryRow(ctx, `DELETE FROM session_tokens WHERE hash = $1 AND kind = 'refresh' RETURNING session_id, expires_at`, digest(refresh)).
				Scan(&session, &expires)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			refused = errors.New("auth: refresh token not found")
			return nil
		}
		if err != nil {
			return err
		}
		if !s.now().Before(expires) {
			refused = errors.New("auth: refresh token expired")
			return nil
		}
		t, err = s.mint(ctx, tx, caller, session)
		return err
	})
	if err != nil {
		return "", auth.Tokens{}, fail(op, err)
	}
	if refused != nil {
		return "", auth.Tokens{}, refused
	}
	return caller, t, nil
}

// Revoke drops every token of the lineage the refresh token names; an unknown
// token is nil.
func (s *Sessions) Revoke(ctx context.Context, refresh string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM session_tokens WHERE session_id IN
		(SELECT session_id FROM session_tokens WHERE hash = $1 AND kind = 'refresh')`, digest(refresh))
	return fail("Revoke", err)
}

// RevokeCaller drops every token of callerID, access and refresh, of every
// lineage. It holds the caller's lock, as Refresh does before it mints, and
// deletes in a statement after taking it, so the delete sees every pair a
// Refresh minted first, and a Refresh after it finds its token gone.
func (s *Sessions) RevokeCaller(ctx context.Context, callerID string) error {
	return fail("RevokeCaller", pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockCaller(ctx, tx, callerID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM session_tokens WHERE caller_id = $1`, callerID)
		return err
	}))
}

// callerLocks is the advisory-lock class of a caller's sessions. A
// two-key lock never shares a key with Migrate's one-key lock.
const callerLocks = 1

// lockCaller holds callerID's lock until tx ends, serializing a Refresh with a
// RevokeCaller of its caller.
func lockCaller(ctx context.Context, tx pgx.Tx, callerID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, callerLocks, callerID)
	return err
}

// mint stores one access and refresh pair on a lineage. Times are cut to the
// microsecond the column holds, so what Issue returns is what Resolve compares.
func (s *Sessions) mint(ctx context.Context, tx pgx.Tx, caller, session string) (auth.Tokens, error) {
	access, err := randomToken()
	if err != nil {
		return auth.Tokens{}, err
	}
	refresh, err := randomToken()
	if err != nil {
		return auth.Tokens{}, err
	}
	now := s.now().Truncate(time.Microsecond)
	accessExp, refreshExp := now.Add(s.accessTTL), now.Add(s.refreshTTL)
	_, err = tx.Exec(ctx, `INSERT INTO session_tokens (hash, kind, session_id, caller_id, expires_at)
		VALUES ($1, 'access', $3, $4, $5), ($2, 'refresh', $3, $4, $6)`,
		digest(access), digest(refresh), session, caller, accessExp, refreshExp)
	if err != nil {
		return auth.Tokens{}, err
	}
	return auth.Tokens{Access: access, AccessExpiry: accessExp, Refresh: refresh, RefreshExpiry: refreshExp}, nil
}

func digest(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// randomToken is 32 bytes of crypto/rand as unpadded base64url.
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
