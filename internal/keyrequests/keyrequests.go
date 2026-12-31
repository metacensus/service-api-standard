// Package keyrequests is store.KeyRequests in Valkey, the store that holds
// sessions, so every replica reads the same requests and none outlives its
// expiry. Each request is a hash under its id, holding its record, its expiry,
// the digest of its session verifier and whether its session was taken, and
// expiring then; each key a request names is a key under its thumbprint,
// holding the latest expiry of the requests naming it, and expiring then. Nothing sweeps: the store drops each
// at its expiry. Every instant a promise turns on is the caller's clock,
// passed into the store, as go/valkey's are.
//
// go/valkey's Client keeps its connection to itself, so KeyRequests dials its
// own, by the same valkey.Config.
package keyrequests

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/valkey"
	vk "github.com/valkey-io/valkey-go"
)

// KeyRequests is store.KeyRequests in the store; safe for concurrent use.
type KeyRequests struct {
	vk      vk.Client
	prefix  string
	timeout time.Duration
	policy  signing.Policy
	now     func() time.Time
}

var _ store.KeyRequests = (*KeyRequests)(nil)

// New connects to the store cfg names, verifying each possession under policy
// on the clock now (time.Now when nil).
func New(cfg valkey.Config, policy signing.Policy, now func() time.Time) (*KeyRequests, error) {
	opt, err := options(cfg)
	if err != nil {
		return nil, err
	}
	c, err := vk.NewClient(opt)
	if err != nil {
		return nil, fmt.Errorf("keyrequests: connect: %w", err)
	}
	if now == nil {
		now = time.Now
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = valkey.DefaultTimeout
	}
	return &KeyRequests{vk: c, prefix: cfg.Prefix, timeout: timeout, policy: policy, now: now}, nil
}

// Close closes the connection to the store.
func (k *KeyRequests) Close() { k.vk.Close() }

var (
	// createScript writes a request unless a live one holds its id, and keeps
	// its key held at least as long. It answers 1, or nil while the id is
	// held. A request already expired is written nowhere. KEYS: the request,
	// its key. ARGV: now and expires in Unix milliseconds, the record, the
	// verifier's digest.
	createScript = vk.NewLuaScript(`
local now, expires = tonumber(ARGV[1]), tonumber(ARGV[2])
local held = tonumber(redis.call('HGET', KEYS[1], 'expires'))
if held and held > now then return false end
if expires <= now then return 1 end
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[1], 'record', ARGV[3], 'expires', ARGV[2], 'verifier', ARGV[4], 'spent', '0')
redis.call('PEXPIREAT', KEYS[1], ARGV[2])
local key = tonumber(redis.call('GET', KEYS[2]))
if not key or key < expires then redis.call('SET', KEYS[2], ARGV[2], 'PXAT', ARGV[2]) end
return 1
`)

	// spendScript marks a live request's session taken under its verifier.
	// It answers 1 for the spend, -1 for another verifier, 0 for a request
	// already spent, and nil for none live. KEYS: the request. ARGV: now in
	// Unix milliseconds, the verifier's digest.
	spendScript = vk.NewLuaScript(`
local rec = redis.call('HMGET', KEYS[1], 'expires', 'verifier', 'spent')
if not rec[1] or tonumber(rec[1]) <= tonumber(ARGV[1]) then return false end
if rec[2] ~= ARGV[2] then return -1 end
if rec[3] == '1' then return 0 end
redis.call('HSET', KEYS[1], 'spent', '1')
return 1
`)
)

// CreateKeyRequest verifies the possession, then writes the request in one
// script, so of concurrent creates under one id one is stored. A possession
// that fails is AlreadyExists still while a live request holds the id.
func (k *KeyRequests) CreateKeyRequest(ctx context.Context, create store.KeyRequestCreate) error {
	const op = "CreateKeyRequest"
	req := create.Request
	keyID, err := k.possesses(req)
	if err == nil {
		err = store.Timely(&v1.Signature{Time: req.GetPossession().GetTime()}, req.GetRecorded())
	}
	if err != nil {
		if _, lerr := k.live(ctx, op, req.GetId()); lerr == nil {
			return store.AlreadyExists
		}
		return err
	}
	doc, err := contract.Marshal(req)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	call, cancel := k.bound(ctx)
	defer cancel()
	err = createScript.Exec(call, k.vk,
		[]string{k.key("keyrequest", req.GetId()), k.key("keyrequest-key", keyID)},
		[]string{millis(k.now()), millis(req.GetExpires().AsTime()), string(doc), digest(create.SessionVerifier)},
	).Error()
	if vk.IsValkeyNil(err) {
		return store.AlreadyExists
	}
	return k.failed(op, err)
}

func (k *KeyRequests) GetKeyRequest(ctx context.Context, id string) (*v1.KeyRequest, error) {
	return k.live(ctx, "GetKeyRequest", id)
}

func (k *KeyRequests) SpendKeyRequest(ctx context.Context, spend store.KeyRequestSpend) error {
	const op = "SpendKeyRequest"
	call, cancel := k.bound(ctx)
	defer cancel()
	spent, err := spendScript.Exec(call, k.vk, []string{k.key("keyrequest", spend.ID)}, []string{millis(k.now()), digest(spend.SessionVerifier)}).AsInt64()
	switch {
	case vk.IsValkeyNil(err):
		return store.NotFound
	case err != nil:
		return k.failed(op, err)
	case spent < 0:
		return store.Unauthenticated
	case spent == 0:
		return store.AlreadyExists
	}
	return nil
}

// KeyRequestHoldsKey reads each key's latest expiry in one command.
func (k *KeyRequests) KeyRequestHoldsKey(ctx context.Context, keyIDs []string) (bool, error) {
	if len(keyIDs) == 0 {
		return false, nil
	}
	keys := make([]string, len(keyIDs))
	for i, id := range keyIDs {
		keys[i] = k.key("keyrequest-key", id)
	}
	call, cancel := k.bound(ctx)
	defer cancel()
	held, err := k.vk.Do(call, k.vk.B().Mget().Key(keys...).Build()).ToArray()
	if err != nil {
		return false, k.failed("KeyRequestHoldsKey", err)
	}
	now := k.now().UnixMilli()
	for _, h := range held {
		if expires, err := h.AsInt64(); err == nil && now < expires {
			return true, nil
		}
	}
	return false, nil
}

// live is the request under id unless it has expired: NotFound if there is
// none.
func (k *KeyRequests) live(ctx context.Context, op, id string) (*v1.KeyRequest, error) {
	call, cancel := k.bound(ctx)
	defer cancel()
	rec, err := k.vk.Do(call, k.vk.B().Hmget().Key(k.key("keyrequest", id)).Field("record", "expires").Build()).ToArray()
	if err != nil {
		return nil, k.failed(op, err)
	}
	doc, derr := rec[0].ToString()
	expires, eerr := rec[1].AsInt64()
	if derr != nil || eerr != nil || k.now().UnixMilli() >= expires {
		return nil, store.NotFound
	}
	req := &v1.KeyRequest{}
	if err := contract.Unmarshal([]byte(doc), req); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return req, nil
}

// possesses verifies the request's possession as its key's signature over
// Key{public_key, credential_id, user_id}, answering the key's thumbprint.
func (k *KeyRequests) possesses(req *v1.KeyRequest) (string, error) {
	pub, err := signing.DecodePublicKey(req.GetPublicKey())
	if err != nil {
		return "", store.Errf(store.SignatureInvalid, "CreateKeyRequest", err)
	}
	keyID, err := signing.KeyID(pub)
	if err != nil {
		return "", store.Errf(store.SignatureInvalid, "CreateKeyRequest", err)
	}
	content := &v1.Key{PublicKey: req.GetPublicKey(), CredentialId: req.GetCredentialId(), UserId: req.GetUserId()}
	possession := req.GetPossession()
	sig := &v1.Signature{KeyId: keyID, Time: possession.GetTime(), Assertion: possession.GetAssertion()}
	if err := signing.VerifyUser(pub, content, signing.Interpretation(content), sig, k.policy); err != nil {
		return "", store.Errf(store.SignatureInvalid, "CreateKeyRequest", err)
	}
	return keyID, nil
}

// bound is ctx ending by the timeout, under which each call to the store runs.
func (k *KeyRequests) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, k.timeout)
}

// failed is a call's error: every failure of the store to answer is
// Unavailable.
func (k *KeyRequests) failed(op string, err error) error {
	if err == nil {
		return nil
	}
	return store.Errf(store.Unavailable, op, err)
}

func (k *KeyRequests) key(kind, id string) string { return k.prefix + kind + ":" + id }

// digest is the SHA-256 of a session verifier, which the store keeps and
// compares in its place, so how long the comparison takes says nothing of the
// verifier itself.
func digest(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return hex.EncodeToString(sum[:])
}

func millis(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

// topologyRefresh is how often the client asks the Sentinels which node is
// primary, beside the failover events it hears, as go/valkey's does.
const topologyRefresh = 5 * time.Second

// options is cfg as the client takes it, read as go/valkey's Client reads it.
func options(cfg valkey.Config) (vk.ClientOption, error) {
	switch {
	case len(cfg.Sentinels) == 0:
		return vk.ClientOption{}, errors.New("keyrequests: Config.Sentinels is required")
	case cfg.MasterSet == "":
		return vk.ClientOption{}, errors.New("keyrequests: Config.MasterSet is required")
	case cfg.Prefix == "":
		return vk.ClientOption{}, errors.New("keyrequests: Config.Prefix is required")
	case cfg.CAPEM != nil && cfg.CAFile != "":
		return vk.ClientOption{}, errors.New("keyrequests: set Config.CAPEM or Config.CAFile, not both")
	}
	pem := cfg.CAPEM
	if cfg.CAFile != "" {
		b, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return vk.ClientOption{}, fmt.Errorf("keyrequests: read Config.CAFile: %w", err)
		}
		pem = b
	}
	var tlsConfig *tls.Config
	if pem != nil {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return vk.ClientOption{}, errors.New("keyrequests: the CA holds no PEM certificate")
		}
		tlsConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return vk.ClientOption{
		InitAddress: cfg.Sentinels,
		Username:    cfg.Username,
		Password:    cfg.Password,
		TLSConfig:   tlsConfig,
		Sentinel: vk.SentinelOption{
			MasterSet:               cfg.MasterSet,
			Username:                cfg.SentinelUsername,
			Password:                cfg.SentinelPassword,
			TLSConfig:               tlsConfig,
			TopologyRefreshInterval: topologyRefresh,
		},
		// Every read here is of state another replica may change.
		DisableCache: true,
	}, nil
}
