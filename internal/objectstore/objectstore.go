// Package objectstore holds the bytes of the files members upload in an S3
// bucket, one object per sha256, and sweeps away the objects no file names.
package objectstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/kit"
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/store"
)

// prefix leads every key: the kind of the bytes, then the hash that
// addresses them. No key names a record.
const prefix = "publication-file/sha256/"

const (
	// Grace is how long an object stays unnamed before the sweep may delete
	// it: longer than any upload takes from its put to its file's record.
	Grace = 24 * time.Hour
	// sweepInterval is how often Sweeper.Run sweeps.
	sweepInterval = time.Hour
	// callTimeout bounds each S3 call made while a put row is locked, so a
	// hung call cannot hold the lock.
	callTimeout = time.Minute
	// putAttempts is how many times PutBytes writes while S3 answers
	// ConditionalRequestConflict, a concurrent write of the same key.
	putAttempts = 3
	// putRetryWait is the pause between those attempts.
	putRetryWait = 50 * time.Millisecond
)

// Objects is the part of the S3 client Bytes calls.
type Objects interface {
	s3.ListObjectsV2APIClient
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

// Bytes is store.Bytes over a bucket, with each address's last put recorded
// in publication_file_puts, which keeps a put and the sweep's delete of one
// address from interleaving.
type Bytes struct {
	pool    *pgxpool.Pool
	objects Objects
	bucket  string
	now     func() time.Time
}

var _ store.Bytes = (*Bytes)(nil)

// New returns a Bytes over bucket, recording puts in pool at the times now
// gives; Migrate must already have run.
func New(pool *pgxpool.Pool, objects Objects, bucket string, now func() time.Time) *Bytes {
	return &Bytes{pool: pool, objects: objects, bucket: bucket, now: now}
}

// PutBytes records the put, then writes the object if the address holds none.
func (b *Bytes) PutBytes(ctx context.Context, sha256 string, body []byte) error {
	if _, err := b.pool.Exec(ctx, `INSERT INTO publication_file_puts (sha256, put_at) VALUES ($1, $2)
		ON CONFLICT (sha256) DO UPDATE SET put_at = EXCLUDED.put_at`, sha256, b.now()); err != nil {
		return fmt.Errorf("PutBytes: record the put: %w", err)
	}
	var err error
	for attempt := range putAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("PutBytes: %w", ctx.Err())
			case <-time.After(putRetryWait):
			}
		}
		_, err = b.objects.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(b.bucket),
			Key:         aws.String(prefix + sha256),
			Body:        bytes.NewReader(body),
			ContentType: aws.String("application/pdf"),
			Metadata:    map[string]string{"kind": "publication-file"},
			IfNoneMatch: aws.String("*"),
		})
		if errorCode(err) != "ConditionalRequestConflict" {
			break
		}
	}
	if err != nil && errorCode(err) != "PreconditionFailed" { // the address is held
		return fmt.Errorf("PutBytes: %w", err)
	}
	return nil
}

func (b *Bytes) GetBytes(ctx context.Context, sha256 string) ([]byte, error) {
	out, err := b.objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(prefix + sha256)})
	if err != nil {
		if errors.As(err, new(*types.NoSuchKey)) {
			return nil, store.Errf(store.NotFound, "GetBytes", err)
		}
		return nil, fmt.Errorf("GetBytes: %w", err)
	}
	defer out.Body.Close()
	// A stored object is one upload, which the API capped on its way in.
	body, err := kit.ReadAll(out.Body, apiserver.DefaultMaxFileBytes)
	if err != nil {
		return nil, fmt.Errorf("GetBytes: %w", err)
	}
	return body, nil
}

// DeleteBytes deletes the object, which leaves a delete marker in a versioned
// bucket, and its put row.
func (b *Bytes) DeleteBytes(ctx context.Context, sha256 string) error {
	_, err := b.deleteUnless(ctx, sha256, b.now(), func(bool, time.Time) bool { return false })
	return err
}

// Sweep deletes each object last modified before cutoff whose put row is
// also older than cutoff and which no publication file names, then prunes
// every put row older than cutoff. It returns how many objects it deleted; an
// object it fails on is joined into the error, and the rest are still swept.
func (b *Bytes) Sweep(ctx context.Context, cutoff time.Time) (int, error) {
	var deleted int
	var errs []error
	pages := s3.NewListObjectsV2Paginator(b.objects, &s3.ListObjectsV2Input{Bucket: aws.String(b.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return deleted, errors.Join(append(errs, fmt.Errorf("Sweep: list: %w", err))...)
		}
		modified := map[string]time.Time{}
		for _, obj := range page.Contents {
			if at := aws.ToTime(obj.LastModified); at.Before(cutoff) {
				modified[strings.TrimPrefix(aws.ToString(obj.Key), prefix)] = at
			}
		}
		if err := b.dropNamed(ctx, modified); err != nil {
			errs = append(errs, err)
			continue
		}
		for sha256, at := range modified {
			gone, err := b.deleteUnless(ctx, sha256, at, func(named bool, putAt time.Time) bool { return named || !putAt.Before(cutoff) })
			if err != nil {
				errs = append(errs, err)
			} else if gone {
				deleted++
			}
		}
	}
	// A row past cutoff holds nothing back: a put racing this delete either
	// commits first, and the delete skips its newer put_at, or waits and
	// inserts after it.
	if _, err := b.pool.Exec(ctx, `DELETE FROM publication_file_puts WHERE put_at < $1`, cutoff); err != nil {
		errs = append(errs, fmt.Errorf("Sweep: prune: %w", err))
	}
	return deleted, errors.Join(errs...)
}

// dropNamed removes from candidates every digest a publication file names.
// A file once recorded is never removed, so no lock is needed to keep it.
func (b *Bytes) dropNamed(ctx context.Context, candidates map[string]time.Time) error {
	if len(candidates) == 0 {
		return nil
	}
	digests := make([]string, 0, len(candidates))
	for sha256 := range candidates {
		digests = append(digests, sha256)
	}
	rows, err := b.pool.Query(ctx, `SELECT sha256 FROM publication_files WHERE sha256 = ANY($1)`, digests)
	if err != nil {
		return fmt.Errorf("Sweep: read the named: %w", err)
	}
	named, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("Sweep: read the named: %w", err)
	}
	for _, sha256 := range named {
		delete(candidates, sha256)
	}
	return nil
}

// deleteUnless deletes the object at sha256 and its put row unless keep, given
// whether a publication file names the address and when it was last put,
// says to keep it. A missing row is made, put at modified.
func (b *Bytes) deleteUnless(ctx context.Context, sha256 string, modified time.Time, keep func(named bool, putAt time.Time) bool) (bool, error) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("delete %s: %w", sha256, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var named bool
	var putAt time.Time
	if err := tx.QueryRow(ctx, `WITH held AS (
			INSERT INTO publication_file_puts (sha256, put_at) VALUES ($1, $2)
			ON CONFLICT (sha256) DO UPDATE SET put_at = publication_file_puts.put_at
			RETURNING put_at)
		SELECT EXISTS (SELECT 1 FROM publication_files WHERE sha256 = $1), put_at FROM held`, sha256, modified).Scan(&named, &putAt); err != nil {
		return false, fmt.Errorf("delete %s: hold the put: %w", sha256, err)
	}
	if keep(named, putAt) {
		return false, commit(ctx, tx, sha256)
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	_, err = b.objects.DeleteObject(callCtx, &s3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(prefix + sha256)})
	cancel()
	if err != nil {
		return false, fmt.Errorf("delete %s: %w", sha256, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM publication_file_puts WHERE sha256 = $1`, sha256); err != nil {
		return false, fmt.Errorf("delete %s: forget the put: %w", sha256, err)
	}
	return true, commit(ctx, tx, sha256)
}

func commit(ctx context.Context, tx pgx.Tx, sha256 string) error {
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("delete %s: commit: %w", sha256, err)
	}
	return nil
}

// errorCode is the S3 error code err carries, or "".
func errorCode(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

// Sweeper sweeps Bytes every sweepInterval, deleting the objects unnamed for
// longer than Grace by its clock.
type Sweeper struct {
	Bytes  *Bytes
	Logger *slog.Logger
}

// Run sweeps at once, then every sweepInterval, until ctx ends. A failure is
// logged, and the next sweep tries again.
func (s *Sweeper) Run(ctx context.Context) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		deleted, err := s.Bytes.Sweep(ctx, s.Bytes.now().Add(-Grace))
		if deleted > 0 {
			s.Logger.InfoContext(ctx, "unnamed file bytes were deleted", slog.String("event", "file_bytes_swept"), slog.Int("deleted", deleted))
		}
		if err != nil && ctx.Err() == nil {
			s.Logger.WarnContext(ctx, "the files bucket was not swept whole", slog.String("event", "file_bytes_unswept"), slog.String("error", err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
