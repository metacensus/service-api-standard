//go:build integration

package keyrequests_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"github.com/metacensus/service-api-standard/internal/keyrequests"
	"github.com/metacensus/service-api-standard/internal/valkeytest"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// clock is a time the test moves.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// open is a KeyRequests on a clock the test moves.
func open(t *testing.T) (*keyrequests.KeyRequests, *clock) {
	t.Helper()
	c := &clock{t: time.Now().UTC()}
	k, err := keyrequests.New(valkeytest.Config(t), signing.ParticipantPolicy(storetest.Origin), c.now)
	if err != nil {
		t.Fatalf("keyrequests.New: %v", err)
	}
	t.Cleanup(k.Close)
	return k, c
}

// request is a Pending request recorded now, expiring after ttl, naming key
// and proving its possession.
func request(t *testing.T, key *ecdsa.PrivateKey, now time.Time, ttl time.Duration) (*v1.KeyRequest, string) {
	t.Helper()
	public, err := signing.EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("encode the key: %v", err)
	}
	keyID, err := signing.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatalf("thumbprint the key: %v", err)
	}
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		t.Fatalf("draw an id: %v", err)
	}
	req := &v1.KeyRequest{
		Id:           base64.RawURLEncoding.EncodeToString(id),
		Recorded:     timestamppb.New(now),
		Expires:      timestamppb.New(now.Add(ttl)),
		UserId:       store.NewID(store.UserID),
		PublicKey:    public,
		CredentialId: "Y3JlZGVudGlhbA",
		State:        v1.KeyRequest_Pending,
	}
	content := &v1.Key{PublicKey: public, CredentialId: req.GetCredentialId(), UserId: req.GetUserId()}
	at := timestamppb.New(now)
	challenge, err := signing.UserChallenge(content, signing.Interpretation(content), keyID, at)
	if err != nil {
		t.Fatalf("compute the challenge: %v", err)
	}
	assertion, err := signing.Assert(key, challenge, signing.AuthenticatorData(storetest.RPID, signing.FlagUP|signing.FlagUV),
		signing.ClientData{Type: signing.TypeGet, Origin: storetest.Origin})
	if err != nil {
		t.Fatalf("assert: %v", err)
	}
	req.Possession = &v1.KeyRequest_Possession{Assertion: assertion, Time: at}
	return req, keyID
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	return key
}

// TestKeyRequests_ExpireOnTheClock: a request written while live is absent
// once the store's clock passes its expires, and its id is free again, under
// the verifier it is posted again with.
func TestKeyRequests_ExpireOnTheClock(t *testing.T) {
	k, c := open(t)
	ctx := t.Context()
	req, keyID := request(t, newKey(t), c.now(), 10*time.Minute)
	if err := k.CreateKeyRequest(ctx, store.KeyRequestCreate{Request: req, SessionVerifier: "first"}); err != nil {
		t.Fatalf("CreateKeyRequest = %v, want nil", err)
	}
	if err := k.CreateKeyRequest(ctx, store.KeyRequestCreate{Request: req}); store.KindOf(err) != store.AlreadyExists {
		t.Fatalf("CreateKeyRequest while live = %v, want AlreadyExists", err)
	}

	c.pass(10 * time.Minute)

	if _, err := k.GetKeyRequest(ctx, req.GetId()); store.KindOf(err) != store.NotFound {
		t.Errorf("GetKeyRequest after expires = %v, want NotFound", err)
	}
	if err := k.SpendKeyRequest(ctx, store.KeyRequestSpend{ID: req.GetId(), SessionVerifier: "first"}); store.KindOf(err) != store.NotFound {
		t.Errorf("SpendKeyRequest after expires = %v, want NotFound", err)
	}
	if held, err := k.KeyRequestHoldsKey(ctx, []string{keyID}); err != nil || held {
		t.Errorf("KeyRequestHoldsKey after expires = %v, %v; want false, nil", held, err)
	}
	again, _ := request(t, newKey(t), c.now(), 10*time.Minute)
	again.Id = req.GetId()
	if err := k.CreateKeyRequest(ctx, store.KeyRequestCreate{Request: again, SessionVerifier: "second"}); err != nil {
		t.Fatalf("CreateKeyRequest under the expired id = %v, want nil", err)
	}
	got, err := k.GetKeyRequest(ctx, again.GetId())
	if err != nil || got.GetPublicKey() != again.GetPublicKey() {
		t.Errorf("GetKeyRequest = %v, %v; want the request posted again", got, err)
	}
	if err := k.SpendKeyRequest(ctx, store.KeyRequestSpend{ID: again.GetId(), SessionVerifier: "first"}); store.KindOf(err) != store.Unauthenticated {
		t.Errorf("SpendKeyRequest under the expired request's verifier = %v, want Unauthenticated", err)
	}
	if err := k.SpendKeyRequest(ctx, store.KeyRequestSpend{ID: again.GetId(), SessionVerifier: "second"}); err != nil {
		t.Errorf("SpendKeyRequest under its own verifier = %v, want nil", err)
	}
}

// TestKeyRequests_KeyHeldByTheLaterRequest: a key two requests name is held
// until the later of them expires.
func TestKeyRequests_KeyHeldByTheLaterRequest(t *testing.T) {
	k, c := open(t)
	ctx := t.Context()
	key := newKey(t)
	later, keyID := request(t, key, c.now(), 10*time.Minute)
	earlier, _ := request(t, key, c.now(), 5*time.Minute)
	for _, req := range []*v1.KeyRequest{later, earlier} {
		if err := k.CreateKeyRequest(ctx, store.KeyRequestCreate{Request: req}); err != nil {
			t.Fatalf("CreateKeyRequest = %v, want nil", err)
		}
	}

	c.pass(5 * time.Minute)
	if held, err := k.KeyRequestHoldsKey(ctx, []string{keyID}); err != nil || !held {
		t.Errorf("KeyRequestHoldsKey once the earlier expires = %v, %v; want true, nil", held, err)
	}

	c.pass(5 * time.Minute)
	if held, err := k.KeyRequestHoldsKey(ctx, []string{keyID}); err != nil || held {
		t.Errorf("KeyRequestHoldsKey once the later expires = %v, %v; want false, nil", held, err)
	}
}
