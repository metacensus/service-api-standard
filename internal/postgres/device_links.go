package postgres

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
)

// DeviceLinks is store.DeviceLinks over the device_links table. Every expiry
// is compared against the injected clock, `expires > $now`, so a link is absent
// from its expiry on. Each create deletes the expired rows first, which leaves
// code unique among live links.
type DeviceLinks struct {
	pool   *pgxpool.Pool
	policy signing.Policy
	now    func() time.Time
}

var _ store.DeviceLinks = (*DeviceLinks)(nil)

// DeviceLinksConfig tunes DeviceLinks; a nil Now takes time.Now.
type DeviceLinksConfig struct {
	Now func() time.Time
}

// NewDeviceLinks returns a DeviceLinks over pool, verifying each possession
// under policy; Migrate must already have run.
func NewDeviceLinks(pool *pgxpool.Pool, policy signing.Policy, cfg DeviceLinksConfig) *DeviceLinks {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &DeviceLinks{pool: pool, policy: policy, now: cfg.Now}
}

func (d *DeviceLinks) CreateDeviceLink(ctx context.Context, link *v1.DeviceLink) error {
	const op = "CreateDeviceLink"
	if _, err := store.ParseID(store.DeviceLinkID, link.GetId()); err != nil {
		return err
	}
	doc, err := contract.Marshal(link)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM device_links WHERE expires <= $1`, d.now()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO device_links (id, code, expires, record) VALUES ($1, $2, $3, $4)`,
			link.GetId(), link.GetCode(), link.GetExpires().AsTime(), doc)
		return err
	}))
}

func (d *DeviceLinks) GetDeviceLink(ctx context.Context, id string) (*v1.DeviceLink, error) {
	return one(ctx, d.pool, "GetDeviceLink", &v1.DeviceLink{}, `SELECT record FROM device_links WHERE id = $1 AND expires > $2`, id, d.now())
}

func (d *DeviceLinks) LookupDeviceLink(ctx context.Context, code string) (*v1.DeviceLink, error) {
	return one(ctx, d.pool, "LookupDeviceLink", &v1.DeviceLink{}, `SELECT record FROM device_links WHERE code = $1 AND expires > $2`, code, d.now())
}

// ClaimDeviceLink locks the live row, then moves it with one UPDATE conditional
// on Pending, so of any number of concurrent claims exactly one finds the row
// Pending.
func (d *DeviceLinks) ClaimDeviceLink(ctx context.Context, id string, claim *v1.DeviceLinkClaim) error {
	const op = "ClaimDeviceLink"
	return fail(op, pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		link, err := one(ctx, tx, op, &v1.DeviceLink{}, `SELECT record FROM device_links WHERE id = $1 AND expires > $2 FOR UPDATE`, id, d.now())
		if err != nil {
			return err
		}
		link.State, link.Claim = v1.DeviceLink_Claimed, claim
		doc, err := contract.Marshal(link)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE device_links SET record = $2 WHERE id = $1 AND record->>'state' = $3`,
			id, doc, v1.DeviceLink_Pending.String())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return store.AlreadyExists
		}
		return nil
	}))
}

// ProveDeviceLink holds the row's lock from the read to the write, so the
// possession is checked against the state it moves.
func (d *DeviceLinks) ProveDeviceLink(ctx context.Context, id string, possession *v1.DeviceLinkPossession) error {
	const op = "ProveDeviceLink"
	return fail(op, pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		link, err := one(ctx, tx, op, &v1.DeviceLink{}, `SELECT record FROM device_links WHERE id = $1 AND expires > $2 FOR UPDATE`, id, d.now())
		if err != nil {
			return err
		}
		switch link.GetState() {
		case v1.DeviceLink_Pending:
			return store.InvalidContent
		case v1.DeviceLink_Proven:
			return store.AlreadyExists
		}
		if err := d.possesses(link, possession); err != nil {
			return store.Errf(store.SignatureInvalid, op, err)
		}
		if err := store.Timely(&v1.Signature{Time: possession.GetTime()}, possession.GetRecorded()); err != nil {
			return err
		}
		link.State, link.Possession = v1.DeviceLink_Proven, possession
		doc, err := contract.Marshal(link)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE device_links SET record = $2 WHERE id = $1`, id, doc)
		return err
	}))
}

// DeviceLinkHoldsKey reads every live row, whatever its state, and compares
// each link's key's thumbprint against keyIDs.
func (d *DeviceLinks) DeviceLinkHoldsKey(ctx context.Context, keyIDs []string) (bool, error) {
	links, err := many(ctx, d.pool, "DeviceLinkHoldsKey", func() *v1.DeviceLink { return &v1.DeviceLink{} },
		`SELECT record FROM device_links WHERE expires > $1`, d.now())
	if err != nil {
		return false, err
	}
	for _, link := range links {
		pub, err := signing.DecodePublicKey(link.GetPublicKey())
		if err != nil {
			continue
		}
		if keyID, err := signing.KeyID(pub); err == nil && slices.Contains(keyIDs, keyID) {
			return true, nil
		}
	}
	return false, nil
}

// possesses verifies possession as the link's key's signature over the key
// bound to the account that claimed the link.
func (d *DeviceLinks) possesses(link *v1.DeviceLink, possession *v1.DeviceLinkPossession) error {
	pub, err := signing.DecodePublicKey(link.GetPublicKey())
	if err != nil {
		return err
	}
	keyID, err := signing.KeyID(pub)
	if err != nil {
		return err
	}
	content := &v1.Key{PublicKey: link.GetPublicKey(), CredentialId: link.GetCredentialId(), UserId: link.GetClaim().GetUserId()}
	sig := &v1.Signature{KeyId: keyID, Time: possession.GetTime(), Assertion: possession.GetAssertion()}
	return signing.VerifyUser(pub, content, signing.Interpretation(content), sig, d.policy)
}
