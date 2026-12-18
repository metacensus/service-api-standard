//go:build integration

package postgres_test

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/auth"
	"github.com/metacensus/library-api/go/auth/challengetest"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

func TestChallenges_Conformance(t *testing.T) {
	pool := pgtest.Shared(t)
	challengetest.Run(t, challengetest.Harness{
		Open: func(t *testing.T, now func() time.Time) auth.Challenges {
			return postgres.NewChallenges(pool, postgres.ChallengesConfig{Now: now})
		},
	})
}

func TestChallenges_StoresOnlyHashes(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	challenge, _, err := postgres.NewChallenges(pool, postgres.ChallengesConfig{}).Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hash []byte
	if err := pool.QueryRow(ctx, `SELECT hash FROM login_challenges`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(challenge)
	if !bytes.Equal(hash, want[:]) {
		t.Errorf("hash = %x, want the SHA-256 of the challenge", hash)
	}
}

func TestChallenges_IssueSweepsExpiredRows(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	now := time.Now()
	c := postgres.NewChallenges(pool, postgres.ChallengesConfig{Now: func() time.Time { return now }, TTL: time.Minute})
	if _, _, err := c.Issue(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, _, err := c.Issue(ctx); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM login_challenges`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("rows after the second Issue = %d, want only its own", rows)
	}
}
