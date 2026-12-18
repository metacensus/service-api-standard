// Package signtest signs as a participant for tests, shaped like a
// user-verified passkey assertion for one relying party.
package signtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Participant is one signer: a key and the relying party it asserts for. KeyID
// is the key's thumbprint, and PublicKey is the encoding a sign-up or an
// enrollment carries. Its methods fail the test they were made in.
type Participant struct {
	t         *testing.T
	rpID      string
	origin    string
	key       *ecdsa.PrivateKey
	KeyID     string
	PublicKey string // as SignUpRequest.public_key carries it
}

// New returns a participant with a fresh key, signing for rpID at origin.
func New(t *testing.T, rpID, origin string) *Participant {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyID, err := signing.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatalf("thumbprint key: %v", err)
	}
	publicKey, err := signing.EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}
	return &Participant{t: t, rpID: rpID, origin: origin, key: key, KeyID: keyID, PublicKey: publicKey}
}

// Sign returns the interpretation and the user signature over content.
func (p *Participant) Sign(content proto.Message) (*v1.Interpretation, *v1.Signature) {
	p.t.Helper()
	interp := signing.Interpretation(content)
	at := timestamppb.Now()
	challenge, err := signing.UserChallenge(content, interp, p.KeyID, at)
	if err != nil {
		p.t.Fatalf("compute challenge: %v", err)
	}
	authData := signing.AuthenticatorData(p.rpID, signing.FlagUP|signing.FlagUV)
	assertion, err := signing.Assert(p.key, challenge, authData, signing.ClientData{Type: signing.TypeGet, Origin: p.origin})
	if err != nil {
		p.t.Fatalf("assert: %v", err)
	}
	return interp, &v1.Signature{KeyId: p.KeyID, Time: at, Assertion: assertion}
}

// Login returns the assertion a login over challenge carries: a webauthn.get
// by this key, user-verified, for the participant's relying party.
func (p *Participant) Login(challenge []byte) *v1.Signature_Assertion {
	p.t.Helper()
	authData := signing.AuthenticatorData(p.rpID, signing.FlagUP|signing.FlagUV)
	assertion, err := signing.Assert(p.key, challenge, authData, signing.ClientData{Type: signing.TypeGet, Origin: p.origin})
	if err != nil {
		p.t.Fatalf("assert: %v", err)
	}
	return assertion
}
