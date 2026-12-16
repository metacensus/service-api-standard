package postgres

import (
	"context"
	"regexp"

	"github.com/jackc/pgx/v5"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

// validateProp refuses a prop that names no topic, or whose author is not the
// caller; one that names a missing topic is the foreign key's to refuse.
func validateProp(callerID string, p *v1.PropSigned) error {
	if p.GetContent().GetTopicId() == "" || p.GetAuthorId() != callerID {
		return store.InvalidContent
	}
	return nil
}

// validateVote refuses a vote missing an id or cast in someone else's name.
func validateVote(callerID string, v *v1.VoteSigned) error {
	c := v.GetContent()
	if c.GetTopicId() == "" || c.GetPropId() == "" || c.GetUserId() == "" || c.GetUserId() != callerID {
		return store.InvalidContent
	}
	return nil
}

// validatePublication refuses a publication with no identifier, and an
// identifier that names no scheme or holds no value.
func validatePublication(p *v1.Publication) error {
	if len(p.GetIdentifiers()) == 0 {
		return store.InvalidContent
	}
	for _, id := range p.GetIdentifiers() {
		if id.GetScheme() == v1.Identifier_Unspecified || id.GetValue() == "" {
			return store.InvalidContent
		}
	}
	return nil
}

// validateVersion refuses a version with no stage, and an identifier that
// names no scheme or holds no value; one naming a missing publication is the
// foreign key's to refuse.
func validateVersion(v *v1.PublicationVersion) error {
	if v.GetStage() == v1.PublicationVersion_Unspecified {
		return store.InvalidContent
	}
	for _, id := range v.GetIdentifiers() {
		if id.GetScheme() == v1.Identifier_Unspecified || id.GetValue() == "" {
			return store.InvalidContent
		}
	}
	return nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validateFile refuses a file whose sha256 is not 64 lowercase hex characters.
func validateFile(f *v1.PublicationFileSigned) error {
	if !sha256Hex.MatchString(f.GetContent().GetSha256()) {
		return store.InvalidContent
	}
	return nil
}

// validatePaper refuses a paper missing either id; one naming a missing
// record is the foreign keys' to refuse.
func validatePaper(p *v1.PaperSigned) error {
	c := p.GetContent()
	if c.GetTopicId() == "" || c.GetPublicationId() == "" {
		return store.InvalidContent
	}
	return nil
}

// validateTarget holds a prop's target to its type: a UserAdmit names an
// enrolled user who is not yet a member of the topic, a UserExpulse names a
// member, and no other type names anyone.
func validateTarget(ctx context.Context, tx pgx.Tx, p *v1.PropSigned) error {
	c := p.GetContent()
	typ, target := c.GetType(), c.GetTarget().GetUserId()
	if typ != v1.Prop_UserAdmit && typ != v1.Prop_UserExpulse {
		if c.GetTarget() != nil {
			return store.InvalidContent
		}
		return nil
	}
	if target == "" {
		return store.InvalidContent
	}
	var enrolled, member bool
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM users WHERE id = $2),
		EXISTS (SELECT 1 FROM topics t JOIN user_keys k ON k.key_id = t.record #>> '{userSignature,keyId}'
			WHERE t.id = $1 AND k.user_id = $2)`, c.GetTopicId(), target).Scan(&enrolled, &member); err != nil {
		return err
	}
	if typ == v1.Prop_UserAdmit && (!enrolled || member) || typ == v1.Prop_UserExpulse && !member {
		return store.InvalidContent
	}
	return nil
}

// subjectPaper holds a prop's subject to its type without reading the store:
// a paper type names a paper, whose id it returns, and no other type names
// any, so it returns "".
func subjectPaper(c *v1.Prop) (paperID string, err error) {
	switch c.GetType() {
	case v1.Prop_PaperScreen, v1.Prop_PaperEligible, v1.Prop_PaperExtractionComplete, v1.Prop_PaperIncludeMetaAnalysis:
		if c.GetSubject().GetPaperId() == "" {
			return "", store.InvalidContent
		}
		return c.GetSubject().GetPaperId(), nil
	}
	if c.GetSubject() != nil {
		return "", store.InvalidContent
	}
	return "", nil
}

// validateSubject holds a prop's subject to its type: a paper type names a
// paper held under the prop's topic, one whose content was removed included,
// and no other type names any.
func validateSubject(ctx context.Context, tx pgx.Tx, p *v1.PropSigned) error {
	c := p.GetContent()
	paperID, err := subjectPaper(c)
	if err != nil || paperID == "" {
		return err
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM papers WHERE topic_id = $1 AND id = $2)`,
		c.GetTopicId(), paperID).Scan(&held); err != nil {
		return err
	}
	if !held {
		return store.InvalidContent
	}
	return nil
}
