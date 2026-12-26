//go:build integration

package postgres_test

import (
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/signtest"
)

// TestListCredentials holds ListCredentials's promise: the credential of
// every key an account holds and has not revoked, the sign-up key's first,
// then the enrolled keys oldest first, with the account's user handle.
func TestListCredentials(t *testing.T) {
	const handle = "dGVzdC11c2VyLWhhbmRsZQ"
	ctx := t.Context()

	// open creates an account with the sign-up credential and two devices.
	open := func(t *testing.T) (*postgres.Store, account, []string) {
		t.Helper()
		s := postgres.New(pgtest.Fresh(t), policy)
		a := account{id: store.NewID(store.UserID), signUp: signtest.New(t, storetest.RPID, storetest.Origin)}
		user := &v1.UserSigned{Id: a.id, Recorded: timestamppb.Now(), Content: &v1.User{Email: a.id + "@example.test"}}
		user.Interpretation, user.UserSignature = a.signUp.Sign(user.GetContent())
		if err := s.CreateAccount(ctx, user, a.signUp.PublicKey, "c-signup", handle); err != nil {
			t.Fatalf("CreateAccount: %v", err)
		}
		creds := []string{"c-signup"}
		for _, id := range []string{"c-one", "c-two"} {
			dev := signtest.New(t, storetest.RPID, storetest.Origin)
			key := &v1.KeySigned{Id: store.NewID(store.KeyID), Recorded: timestamppb.Now(), Content: &v1.Key{UserId: a.id, PublicKey: dev.PublicKey, CredentialId: id}}
			key.Interpretation, key.UserSignature = a.signUp.Sign(key.GetContent())
			_, possession := dev.Sign(key.GetContent())
			if err := s.EnrollKey(ctx, a.id, key, possession); err != nil {
				t.Fatalf("EnrollKey: %v", err)
			}
			a.devices = append(a.devices, dev)
			creds = append(creds, id)
		}
		return s, a, creds
	}
	want := func(a account, creds []string, keyIDs []string) *v1.CredentialList {
		out := &v1.CredentialList{UserHandle: handle}
		for i := range creds {
			out.Items = append(out.Items, &v1.Credential{CredentialId: creds[i], KeyId: keyIDs[i]})
		}
		return out
	}

	t.Run("sign-up key first, then enrolled keys oldest first", func(t *testing.T) {
		s, a, creds := open(t)
		got, err := s.ListCredentials(ctx, a.id)
		if err != nil {
			t.Fatalf("ListCredentials: %v", err)
		}
		w := want(a, creds, []string{a.signUp.KeyID, a.devices[0].KeyID, a.devices[1].KeyID})
		if !proto.Equal(got, w) {
			t.Errorf("got %v, want %v", got, w)
		}
	})
	t.Run("another account's credentials never appear", func(t *testing.T) {
		s, a, _ := open(t)
		other := enrolAccount(t, s, 1)
		got, err := s.ListCredentials(ctx, other.id)
		if err != nil {
			t.Fatalf("ListCredentials: %v", err)
		}
		if len(got.GetItems()) != 2 || got.GetItems()[0].GetKeyId() != other.signUp.KeyID {
			t.Errorf("got %v, want other's two keys only (not %s's)", got, a.id)
		}
	})
	t.Run("a revoked enrolled key is left out", func(t *testing.T) {
		s, a, creds := open(t)
		if err := s.CreateKeyRevocation(ctx, a.id, a.revocation(a.devices[0].KeyID)); err != nil {
			t.Fatalf("CreateKeyRevocation: %v", err)
		}
		got, err := s.ListCredentials(ctx, a.id)
		if err != nil {
			t.Fatalf("ListCredentials: %v", err)
		}
		w := want(a, []string{creds[0], creds[2]}, []string{a.signUp.KeyID, a.devices[1].KeyID})
		if !proto.Equal(got, w) {
			t.Errorf("got %v, want %v", got, w)
		}
	})
	t.Run("a revoked sign-up key is left out", func(t *testing.T) {
		s, a, creds := open(t)
		if err := s.CreateKeyRevocation(ctx, a.id, signedBy(a.devices[0], a, a.signUp.KeyID)); err != nil {
			t.Fatalf("CreateKeyRevocation: %v", err)
		}
		got, err := s.ListCredentials(ctx, a.id)
		if err != nil {
			t.Fatalf("ListCredentials: %v", err)
		}
		w := want(a, creds[1:], []string{a.devices[0].KeyID, a.devices[1].KeyID})
		if !proto.Equal(got, w) {
			t.Errorf("got %v, want %v", got, w)
		}
	})
	t.Run("no such user", func(t *testing.T) {
		s, _, _ := open(t)
		if _, err := s.ListCredentials(ctx, store.NewID(store.UserID)); store.KindOf(err) != store.NotFound {
			t.Errorf("err = %v, want NotFound", err)
		}
	})
}

// signedBy is a's revocation of keyID, signed by device.
func signedBy(device *signtest.Participant, a account, keyID string) *v1.KeyRevocationSigned {
	r := &v1.KeyRevocationSigned{Id: store.NewID(store.KeyRevocationID), Recorded: timestamppb.Now(), Content: &v1.KeyRevocation{UserId: a.id, KeyIds: []string{keyID}}}
	r.Interpretation, r.UserSignature = device.Sign(r.GetContent())
	return r
}
