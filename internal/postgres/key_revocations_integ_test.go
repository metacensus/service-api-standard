//go:build integration

package postgres_test

import (
	"sync"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/signtest"
)

// account is a user enrolled with its sign-up key and devices more keys.
type account struct {
	id      string
	signUp  *signtest.Participant
	devices []*signtest.Participant
}

func enrolAccount(t *testing.T, s *postgres.Store, devices int) account {
	t.Helper()
	ctx := t.Context()
	a := account{id: store.NewID(store.UserID), signUp: signtest.New(t, storetest.RPID, storetest.Origin)}
	user := &v1.UserSigned{Id: a.id, Recorded: timestamppb.Now(), Content: &v1.User{Email: a.id + "@example.test"}}
	user.Interpretation, user.UserSignature = a.signUp.Sign(user.GetContent())
	if err := s.CreateAccount(ctx, user, a.signUp.PublicKey, "Y3JlZA", "aGFuZGxl"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	for range devices {
		dev := signtest.New(t, storetest.RPID, storetest.Origin)
		key := &v1.KeySigned{Id: store.NewID(store.KeyID), Recorded: timestamppb.Now(), Content: &v1.Key{UserId: a.id, PublicKey: dev.PublicKey}}
		key.Interpretation, key.UserSignature = a.signUp.Sign(key.GetContent())
		_, possession := dev.Sign(key.GetContent())
		if err := s.EnrollKey(ctx, a.id, key, possession); err != nil {
			t.Fatalf("EnrollKey: %v", err)
		}
		a.devices = append(a.devices, dev)
	}
	return a
}

// revocation is a's revocation of keyIDs, signed by signer.
func (a account) revocation(signer *signtest.Participant, keyIDs ...string) *v1.KeyRevocationSigned {
	r := &v1.KeyRevocationSigned{Id: store.NewID(store.KeyRevocationID), Recorded: timestamppb.Now(), Content: &v1.KeyRevocation{UserId: a.id, KeyIds: keyIDs}}
	r.Interpretation, r.UserSignature = signer.Sign(r.GetContent())
	return r
}

// TestRevokedKeys_OnlyGrow holds the trigger: no statement takes a key off
// revoked_keys or rewrites its row.
func TestRevokedKeys_OnlyGrow(t *testing.T) {
	tests := []struct {
		name  string
		sql   string // over $1, the revoked key's id, unless whole
		whole bool
	}{
		{name: "error - update", sql: `UPDATE revoked_keys SET recorded = now() WHERE key_id = $1`},
		{name: "error - update of the key", sql: `UPDATE revoked_keys SET key_id = key_id || 'x' WHERE key_id = $1`},
		{name: "error - delete", sql: `DELETE FROM revoked_keys WHERE key_id = $1`},
		{name: "error - truncate", sql: `TRUNCATE revoked_keys`, whole: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.Fresh(t)
			s := postgres.New(pool, policy)
			a := enrolAccount(t, s, 1)
			revoked := a.devices[0].KeyID
			if err := s.CreateKeyRevocation(ctx, a.id, a.revocation(a.signUp, revoked)); err != nil {
				t.Fatalf("CreateKeyRevocation: %v", err)
			}

			args := []any{revoked}
			if tt.whole {
				args = nil
			}
			if _, err := pool.Exec(ctx, tt.sql, args...); err == nil {
				t.Errorf("%s succeeded, want it refused", tt.sql)
			}

			var held bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM revoked_keys WHERE key_id = $1)`, revoked).Scan(&held); err != nil {
				t.Fatal(err)
			}
			if !held {
				t.Errorf("revoked_keys no longer holds %s", revoked)
			}
		})
	}
}

// TestStore_CreateKeyRevocationConcurrent holds the floor of one live key
// under concurrency: of two revocations that together leave none, exactly one
// is stored and the other is InvalidContent. Each is signed by the key it
// names, so the one that loses is still signed by a live key and meets the
// floor rather than the signer check.
func TestStore_CreateKeyRevocationConcurrent(t *testing.T) {
	ctx := t.Context()
	s := postgres.New(pgtest.Shared(t), policy)
	for range 20 {
		a := enrolAccount(t, s, 1)
		revocations := []*v1.KeyRevocationSigned{a.revocation(a.signUp, a.signUp.KeyID), a.revocation(a.devices[0], a.devices[0].KeyID)}
		errs := make([]error, len(revocations))
		var wg sync.WaitGroup
		for i, r := range revocations {
			wg.Go(func() { errs[i] = s.CreateKeyRevocation(ctx, a.id, r) })
		}
		wg.Wait()

		stored, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				stored++
			case store.KindOf(err) == store.InvalidContent:
				refused++
			default:
				t.Fatalf("CreateKeyRevocation = %v, want nil or InvalidContent", err)
			}
		}
		if stored != 1 || refused != 1 {
			t.Fatalf("stored %d and refused %d of two revocations that together leave no live key, want 1 and 1", stored, refused)
		}
		listed, err := s.ListKeyRevocations(ctx, a.id)
		if err != nil {
			t.Fatal(err)
		}
		if len(listed) != 1 {
			t.Fatalf("ListKeyRevocations = %d revocations, want 1", len(listed))
		}
	}
}
