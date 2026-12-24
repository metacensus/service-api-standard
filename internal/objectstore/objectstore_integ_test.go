//go:build integration

package objectstore_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"

	"github.com/metacensus/service-api-standard/internal/objectstore"
	"github.com/metacensus/service-api-standard/internal/objectstore/s3test"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

func TestBytes_Conformance(t *testing.T) {
	storetest.RunBytes(t, storetest.BytesHarness{
		Open: func(t *testing.T) store.Bytes {
			client, bucket := s3test.Bucket(t)
			return objectstore.New(pgtest.Shared(t), client, bucket, time.Now)
		},
	})
}

func TestBytes_PutBytes(t *testing.T) {
	client, bucket := s3test.Bucket(t)
	b := objectstore.New(pgtest.Shared(t), client, bucket, time.Now)
	sha, body := drafted(t)
	if err := b.PutBytes(t.Context(), sha, body); err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	head, err := client.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("publication-file/sha256/" + sha)})
	if err != nil {
		t.Fatalf("HeadObject at the hash's key: %v", err)
	}
	if got := aws.ToString(head.ContentType); got != "application/pdf" {
		t.Errorf("content type = %q, want application/pdf", got)
	}
	if got := head.Metadata["kind"]; got != "publication-file" {
		t.Errorf("kind metadata = %q, want publication-file", got)
	}
}

func TestBytes_PutBytesConflicts(t *testing.T) {
	tests := []struct {
		name      string
		conflicts int
		wantErr   bool
	}{
		{name: "success - a conflicting write is retried, and lands", conflicts: 1},
		{name: "error - a write that conflicts on every attempt fails", conflicts: 3, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, bucket := s3test.Bucket(t)
			b := objectstore.New(pgtest.Shared(t), &failing{Objects: client, putConflicts: tt.conflicts}, bucket, time.Now)
			sha, body := drafted(t)

			err := b.PutBytes(t.Context(), sha, body)

			if (err != nil) != tt.wantErr {
				t.Fatalf("PutBytes = %v, want error %t", err, tt.wantErr)
			}
			assertHeld(t, b, sha, body, !tt.wantErr)
		})
	}
}

func TestBytes_SweepFails(t *testing.T) {
	tests := []struct {
		name string
		// fail is told the first orphan's digest and returns the failure.
		fail        func(first string) *failing
		wantDeleted int
	}{
		{
			name:        "error - a failed delete is joined, its object kept, and the next orphan still swept",
			fail:        func(first string) *failing { return &failing{deleteFails: first} },
			wantDeleted: 1,
		},
		{
			name: "error - a failed list is returned, and nothing is deleted",
			fail: func(string) *failing { return &failing{listFails: true} },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, bucket := s3test.Bucket(t)
			pool := pgtest.Fresh(t)
			first, firstBody := drafted(t)
			second, secondBody := drafted(t)
			f := tt.fail(first)
			f.Objects = client
			b := objectstore.New(pool, f, bucket, time.Now)
			for sha, body := range map[string][]byte{first: firstBody, second: secondBody} {
				if err := b.PutBytes(t.Context(), sha, body); err != nil {
					t.Fatalf("PutBytes: %v", err)
				}
			}

			deleted, err := b.Sweep(t.Context(), time.Now().Add(time.Hour))

			if !errors.Is(err, errInjected) {
				t.Errorf("Sweep error = %v, want the injected failure joined", err)
			}
			if deleted != tt.wantDeleted {
				t.Errorf("Sweep deleted %d, want %d", deleted, tt.wantDeleted)
			}
			assertHeld(t, b, first, firstBody, true)
			assertHeld(t, b, second, secondBody, tt.wantDeleted == 0)
		})
	}
}

var errInjected = errors.New("injected S3 failure")

// failing fails the S3 calls its fields name and passes the rest to Objects.
type failing struct {
	objectstore.Objects
	putConflicts int    // PutObject answers ConditionalRequestConflict this many times
	deleteFails  string // DeleteObject of this digest fails
	listFails    bool   // ListObjectsV2 fails
}

func (f *failing) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if f.putConflicts > 0 {
		f.putConflicts--
		return nil, &smithy.GenericAPIError{Code: "ConditionalRequestConflict", Message: "a concurrent write of the key"}
	}
	return f.Objects.PutObject(ctx, in, opts...)
}

func (f *failing) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	if aws.ToString(in.Key) == "publication-file/sha256/"+f.deleteFails {
		return nil, errInjected
	}
	return f.Objects.DeleteObject(ctx, in, opts...)
}

func (f *failing) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if f.listFails {
		return nil, errInjected
	}
	return f.Objects.ListObjectsV2(ctx, in, opts...)
}

func TestBytes_Sweep(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name string
		// given runs after the put, before the sweep.
		given    func(t *testing.T, pool *pgxpool.Pool, sha string)
		cutoff   time.Time
		wantGone bool
		wantPut  bool
	}{
		{
			name:     "success - an orphan past grace is deleted",
			cutoff:   now.Add(time.Hour),
			wantGone: true,
		},
		{
			name: "success - an orphan with no put row past grace is deleted",
			given: func(t *testing.T, pool *pgxpool.Pool, sha string) {
				exec(t, pool, `DELETE FROM publication_file_puts WHERE sha256 = $1`, sha)
			},
			cutoff:   now.Add(time.Hour),
			wantGone: true,
		},
		{
			name:   "success - an object a file names is kept, and its put row pruned",
			given:  named,
			cutoff: now.Add(time.Hour),
		},
		{
			name:    "success - an object inside grace is kept",
			cutoff:  now.Add(-objectstore.Grace),
			wantPut: true,
		},
		{
			name: "success - an object put again inside grace is kept",
			given: func(t *testing.T, pool *pgxpool.Pool, sha string) {
				exec(t, pool, `UPDATE publication_file_puts SET put_at = $2 WHERE sha256 = $1`, sha, now.Add(2*time.Hour))
			},
			cutoff:  now.Add(time.Hour),
			wantPut: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, bucket := s3test.Bucket(t)
			pool := pgtest.Fresh(t)
			b := objectstore.New(pool, client, bucket, time.Now)
			sha, body := drafted(t)
			if err := b.PutBytes(t.Context(), sha, body); err != nil {
				t.Fatalf("PutBytes: %v", err)
			}
			if tt.given != nil {
				tt.given(t, pool, sha)
			}

			deleted, err := b.Sweep(t.Context(), tt.cutoff)
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}

			want := 0
			if tt.wantGone {
				want = 1
			}
			if deleted != want {
				t.Errorf("Sweep deleted %d, want %d", deleted, want)
			}
			assertHeld(t, b, sha, body, !tt.wantGone)
			if got := putRows(t, pool, sha); got != tt.wantPut {
				t.Errorf("put row held = %t, want %t", got, tt.wantPut)
			}
		})
	}
}

// TestBytes_SweepRacingPut holds the sweep inside its delete while a put of
// the same address starts: the put waits on the sweep's lock, then writes the
// object again.
func TestBytes_SweepRacingPut(t *testing.T) {
	client, bucket := s3test.Bucket(t)
	pool := pgtest.Fresh(t)
	gate := &gated{Objects: client, deleting: make(chan struct{}), release: make(chan struct{})}
	b := objectstore.New(pool, gate, bucket, time.Now)
	sha, body := drafted(t)
	if err := b.PutBytes(t.Context(), sha, body); err != nil {
		t.Fatalf("PutBytes: %v", err)
	}

	swept := make(chan error, 1)
	go func() {
		_, err := b.Sweep(t.Context(), time.Now().Add(time.Hour))
		swept <- err
	}()
	select {
	case <-gate.deleting:
	case err := <-swept:
		t.Fatalf("Sweep returned %v before deleting the orphan", err)
	}
	put := make(chan error, 1)
	go func() { put <- b.PutBytes(t.Context(), sha, body) }()
	waitForLockWaiter(t, pool)
	select {
	case err := <-put:
		t.Fatalf("PutBytes returned %v while the sweep held the address, want it to wait", err)
	default:
	}
	close(gate.release)

	if err := <-swept; err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if err := <-put; err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	assertHeld(t, b, sha, body, true)
}

// gated holds its one DeleteObject, once it has signalled deleting, until
// release closes or ctx ends.
type gated struct {
	objectstore.Objects
	deleting, release chan struct{}
}

func (g *gated) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	close(g.deleting)
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.Objects.DeleteObject(ctx, in, opts...)
}

// waitForLockWaiter returns once a session of pool's database waits on a lock.
func waitForLockWaiter(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no session waited on the sweep's lock")
}

// drafted is a body unique to this test and its address.
func drafted(t *testing.T) (string, []byte) {
	t.Helper()
	body := append([]byte("%PDF-1.7\n"), rand.Text()...)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), body
}

// named records a publication file of sha, with the publication and version
// it hangs from.
func named(t *testing.T, pool *pgxpool.Pool, sha string) {
	t.Helper()
	id := rand.Text()
	exec(t, pool, `INSERT INTO publications (id, record) VALUES ($1, '{}')`, "publ:"+id)
	exec(t, pool, `INSERT INTO publication_versions (id, publication_id, stage, published, record) VALUES ($1, $2, 'Published', '', '{}')`, "version:"+id, "publ:"+id)
	exec(t, pool, `INSERT INTO publication_files (id, version_id, publication_id, sha256, record) VALUES ($1, $2, $3, $4, '{}')`, "file:"+id, "version:"+id, "publ:"+id, sha)
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func putRows(t *testing.T, pool *pgxpool.Pool, sha string) bool {
	t.Helper()
	var held bool
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM publication_file_puts WHERE sha256 = $1)`, sha).Scan(&held); err != nil {
		t.Fatal(err)
	}
	return held
}

func assertHeld(t *testing.T, b *objectstore.Bytes, sha string, body []byte, want bool) {
	t.Helper()
	got, err := b.GetBytes(t.Context(), sha)
	switch {
	case want && (err != nil || !bytes.Equal(got, body)):
		t.Errorf("GetBytes = %q, %v; want the body held", got, err)
	case !want && !errors.Is(err, store.NotFound):
		t.Errorf("GetBytes = %q, %v; want NotFound", got, err)
	}
}
