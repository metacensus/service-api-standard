package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/auth"
)

// Challenges is auth.Challenges over Postgres. Only the SHA-256 of each
// challenge is stored, and Spend is one DELETE, so a challenge is accepted once
// across every replica. Every expiry is compared against the injected clock,
// never the database's.
type Challenges struct {
	pool *pgxpool.Pool
	now  func() time.Time
	ttl  time.Duration
}

var _ auth.Challenges = (*Challenges)(nil)

// ChallengesConfig tunes Challenges; each zero field takes auth's default.
type ChallengesConfig struct {
	Now func() time.Time
	TTL time.Duration
}

// NewChallenges returns a Challenges over pool; Migrate must already have run.
func NewChallenges(pool *pgxpool.Pool, cfg ChallengesConfig) *Challenges {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.TTL == 0 {
		cfg.TTL = auth.DefaultChallengeTTL
	}
	return &Challenges{pool: pool, now: cfg.Now, ttl: cfg.TTL}
}

// Issue stores a new challenge, deleting up to pruneBatch expired rows in the
// same transaction: the table's only cleanup. SKIP LOCKED keeps a login from
// waiting on a Spend holding the same rows. The expiry is cut to the
// microsecond the column holds, so what Issue returns is what Spend compares.
func (c *Challenges) Issue(ctx context.Context) ([]byte, time.Time, error) {
	challenge := make([]byte, 32)
	if _, err := rand.Read(challenge); err != nil {
		return nil, time.Time{}, err
	}
	now := c.now()
	expires := now.Add(c.ttl).Truncate(time.Microsecond)
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM login_challenges WHERE hash IN
			(SELECT hash FROM login_challenges WHERE expires_at <= $1 LIMIT $2 FOR UPDATE SKIP LOCKED)`, now, pruneBatch); err != nil {
			return err
		}
		h := sha256.Sum256(challenge)
		_, err := tx.Exec(ctx, `INSERT INTO login_challenges (hash, expires_at) VALUES ($1, $2)`, h[:], expires)
		return err
	})
	if err != nil {
		return nil, time.Time{}, fail("Issue", err)
	}
	return challenge, expires, nil
}

// Spend deletes the challenge in one statement, so of any number of concurrent
// Spends exactly one finds the row; an expired one is consumed and refused.
func (c *Challenges) Spend(ctx context.Context, challenge []byte) error {
	h := sha256.Sum256(challenge)
	var expires time.Time
	err := c.pool.QueryRow(ctx, `DELETE FROM login_challenges WHERE hash = $1 RETURNING expires_at`, h[:]).Scan(&expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("auth: challenge not issued, or already spent")
	}
	if err != nil {
		return fail("Spend", err)
	}
	if !c.now().Before(expires) {
		return errors.New("auth: challenge expired")
	}
	return nil
}
