//go:build integration

// Package valkeytest gives integration tests a Valkey reached through a
// Sentinel, as the service reaches its store. One primary and its Sentinel
// start per test binary, and Client hands each test a connection to them under
// a prefix of its own, Config the settings for one; Outage starts a pair of
// the test's own, whose primary the test may stop. testcontainers' Ryuk reaper
// removes every container when the test process exits.
//
// The Sentinel shares the primary's network namespace and each listens on the
// port this host publishes it at, so the primary's address the Sentinel names
// is one this host reaches.
package valkeytest

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"

	"github.com/metacensus/library-api/go/valkey"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	image            = "valkey/valkey:9.0.1-alpine"
	password         = "store-password"
	sentinelUser     = "sentinel"
	sentinelPassword = "sentinel-password"
	masterSet        = "primary-set"
)

var (
	once     sync.Once
	shared   *pair
	startErr error
)

// pair is a primary and the Sentinel watching it.
type pair struct {
	primary, sentinel testcontainers.Container
	sentinelAddr      string
	logsOnce          sync.Once
}

// Client returns a connection to the shared store, under a prefix of the
// test's own, closed when the test ends.
func Client(t *testing.T) *valkey.Client {
	t.Helper()
	return connect(t, Config(t))
}

// Config names the shared store, under a prefix of the test's own.
func Config(t *testing.T) valkey.Config {
	t.Helper()
	once.Do(func() { shared, startErr = boot(context.Background()) })
	if startErr != nil {
		t.Fatalf("valkeytest: %v", startErr)
	}
	shared.logOnFailure(t)
	return shared.config()
}

// Outage returns a connection to a store of the test's own, and stop, which
// takes the store down so that every call to it fails.
func Outage(t *testing.T) (c *valkey.Client, stop func()) {
	t.Helper()
	p, err := boot(t.Context())
	if err != nil {
		t.Fatalf("valkeytest: %v", err)
	}
	p.logOnFailure(t)
	c = connect(t, p.config())
	return c, func() {
		t.Helper()
		if err := p.primary.Stop(context.Background(), nil); err != nil {
			t.Fatalf("valkeytest: stop: %v", err)
		}
	}
}

// config names p's store, under a prefix of its own.
func (p *pair) config() valkey.Config {
	return valkey.Config{
		Sentinels:        []string{p.sentinelAddr},
		MasterSet:        masterSet,
		Password:         password,
		SentinelUsername: sentinelUser,
		SentinelPassword: sentinelPassword,
		Prefix:           "test-" + rand.Text() + ":",
	}
}

func connect(t *testing.T, cfg valkey.Config) *valkey.Client {
	t.Helper()
	c, err := valkey.New(cfg)
	if err != nil {
		t.Fatalf("valkeytest: connect: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func boot(ctx context.Context) (*pair, error) {
	primaryPort, err := freePort()
	if err != nil {
		return nil, err
	}
	sentinelPort, err := freePort()
	if err != nil {
		return nil, err
	}
	p := &pair{sentinelAddr: net.JoinHostPort("127.0.0.1", sentinelPort)}
	// The Sentinel's port is published from the primary, whose namespace it joins.
	p.primary, err = testcontainers.Run(ctx, image,
		testcontainers.WithExposedPorts(primaryPort+"/tcp", sentinelPort+"/tcp"),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.PortBindings = network.PortMap{}
			for _, port := range []string{primaryPort, sentinelPort} {
				hc.PortBindings[network.MustParsePort(port+"/tcp")] = []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: port}}
			}
		}),
		testcontainers.WithCmd("valkey-server", "--port", primaryPort, "--requirepass", password),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections")),
	)
	if err != nil {
		return nil, fmt.Errorf("primary: %w", err)
	}
	// The Sentinel admits a named user alone, its default user off.
	conf := fmt.Sprintf("port %s\nuser default off\nuser %s on >%s +@all\nsentinel monitor %s 127.0.0.1 %s 1\nsentinel auth-pass %s %s\n",
		sentinelPort, sentinelUser, sentinelPassword, masterSet, primaryPort, masterSet, password)
	p.sentinel, err = testcontainers.Run(ctx, image,
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.NetworkMode = container.NetworkMode("container:" + p.primary.GetContainerID())
		}),
		testcontainers.WithCmd("sh", "-c", "printf '"+conf+"' > /tmp/sentinel.conf && exec valkey-sentinel /tmp/sentinel.conf"),
		testcontainers.WithWaitStrategy(wait.ForLog("+monitor master "+masterSet)),
	)
	if err != nil {
		return nil, fmt.Errorf("sentinel: %w", err)
	}
	return p, nil
}

// freePort is a port on this host's loopback that nothing listens on now.
func freePort() (string, error) {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port), nil
}

// logOnFailure prints the pair's recent output once, if t fails.
func (p *pair) logOnFailure(t *testing.T) {
	t.Cleanup(func() {
		if t.Failed() {
			p.logsOnce.Do(func() {
				for name, c := range map[string]testcontainers.Container{"primary": p.primary, "sentinel": p.sentinel} {
					printLogs(t, name, c)
				}
			})
		}
	})
}

// printLogs writes the tail of c's output.
func printLogs(t *testing.T, name string, c testcontainers.Container) {
	r, err := c.Logs(context.Background())
	if err != nil {
		return
	}
	defer r.Close()
	b, _ := io.ReadAll(r) //nolint:errcheck,forbidigo // the logs are a best-effort diagnostic, read whole for a failing test
	if len(b) > 4096 {
		b = b[len(b)-4096:]
	}
	t.Logf("valkey %s container logs (tail):\n%s", name, b)
}
