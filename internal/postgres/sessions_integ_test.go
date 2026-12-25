//go:build integration

package postgres_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/auth"
	"github.com/metacensus/library-api/go/auth/sessiontest"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

const sessionRefreshTTL = time.Hour

func TestSessions_Conformance(t *testing.T) {
	pool := pgtest.Shared(t)
	sessiontest.Run(t, sessiontest.Harness{
		Open: func(t *testing.T, now func() time.Time) auth.Sessions {
			return postgres.NewSessions(pool, postgres.SessionsConfig{Now: now, RefreshTTL: sessionRefreshTTL})
		},
	})
}

func TestSessions_StoresOnlyHashes(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	tok, err := postgres.NewSessions(pool, postgres.SessionsConfig{}).Issue(ctx, "ada")
	if err != nil {
		t.Fatal(err)
	}
	for kind, token := range map[string]string{"access": tok.Access, "refresh": tok.Refresh} {
		var hash []byte
		if err := pool.QueryRow(ctx, `SELECT hash FROM session_tokens WHERE kind = $1`, kind).Scan(&hash); err != nil {
			t.Fatalf("%s row: %v", kind, err)
		}
		want := sha256.Sum256([]byte(token))
		if !bytes.Equal(hash, want[:]) {
			t.Errorf("%s hash = %x, want the SHA-256 of the token", kind, hash)
		}
	}
}

func TestSessions_ConcurrentRefreshWinsOnce(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	s := postgres.NewSessions(pool, postgres.SessionsConfig{})
	tok, err := s.Issue(ctx, "ada")
	if err != nil {
		t.Fatal(err)
	}
	const racers = 8
	results := make(chan error, racers)
	var wg sync.WaitGroup
	for range racers {
		wg.Go(func() {
			_, _, err := s.Refresh(ctx, tok.Refresh)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	won := 0
	for err := range results {
		if err == nil {
			won++
		} else if err.Error() != "auth: refresh token not found" {
			t.Errorf("a losing refresh = %v, want the refusal %q", err, "auth: refresh token not found")
		}
	}
	if won != 1 {
		t.Errorf("%d concurrent refreshes of one token succeeded, want 1", won)
	}
}

func TestSessions_IssuePrunesExpiredRows(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	now := time.Now()
	s := postgres.NewSessions(pool, postgres.SessionsConfig{Now: func() time.Time { return now }, RefreshTTL: time.Hour})
	if _, err := s.Issue(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := s.Issue(ctx, "grace"); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM session_tokens`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Errorf("rows after the second Issue = %d, want only its pair", rows)
	}
}

// TestSessions_RevokeCallerConcurrentRefresh races RevokeCaller with a
// Refresh of each of the caller's lineages and a logout of another: once all
// return, the caller holds no token row, whichever won each race.
func TestSessions_RevokeCallerConcurrentRefresh(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Shared(t)
	s := postgres.NewSessions(pool, postgres.SessionsConfig{})
	const lineages = 16
	for round := range 50 {
		caller := fmt.Sprintf("revoke-caller-%d-%d", round, time.Now().UnixNano())
		var toks []auth.Tokens
		for range lineages + 1 {
			tok, err := s.Issue(ctx, caller)
			if err != nil {
				t.Fatal(err)
			}
			toks = append(toks, tok)
		}
		start := make(chan struct{})
		errs := make(chan error, lineages+1)
		var wg sync.WaitGroup
		for _, tok := range toks[:lineages] {
			wg.Go(func() {
				<-start
				if _, _, err := s.Refresh(ctx, tok.Refresh); err != nil && err.Error() != "auth: refresh token not found" {
					errs <- err
				}
			})
		}
		wg.Go(func() {
			<-start
			if err := s.Revoke(ctx, toks[lineages].Refresh); err != nil {
				errs <- err
			}
		})
		close(start)
		if err := s.RevokeCaller(ctx, caller); err != nil {
			t.Fatalf("RevokeCaller: %v", err)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("a racing Refresh or Revoke = %v, want nil or the refusal", err)
		}

		var rows int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM session_tokens WHERE caller_id = $1`, caller).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Fatalf("round %d: %d token rows of the caller outlive RevokeCaller, want 0", round, rows)
		}
	}
}
