package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/metacensus/library-api/go/kit"
)

// reviewBodyBytes bounds a TokenReview's answer, a few hundred bytes of
// status.
const reviewBodyBytes = 1 << 20

// serviceAccountDir is where the kubelet mounts the API pod's own token and
// the cluster's CA.
const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// TokenReview is a Reviewer over the cluster's TokenReview API. The API's
// own service account needs `create` on `tokenreviews`
// (authentication.k8s.io).
type TokenReview struct {
	// URL is the TokenReview endpoint.
	URL string
	// Audience is the API's: a token minted for any other is refused.
	Audience string
	Client   *http.Client
	// Credential is the API's own token, read on each call: a projected
	// token rotates.
	Credential func() (string, error)
}

// InCluster is a TokenReview from the pod's environment and its mounted
// service account.
func InCluster(audience string) (*TokenReview, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("worker: KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are unset; not in a cluster")
	}
	ca, err := os.ReadFile(filepath.Join(serviceAccountDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("worker: the cluster's CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("worker: the cluster's CA holds no certificate")
	}
	tokenFile := filepath.Join(serviceAccountDir, "token")
	if _, err := os.Stat(tokenFile); err != nil {
		return nil, fmt.Errorf("worker: the API's own service-account token: %w", err)
	}
	return &TokenReview{
		URL:      "https://" + net.JoinHostPort(host, port) + "/apis/authentication.k8s.io/v1/tokenreviews",
		Audience: audience,
		Client: &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
		Credential: func() (string, error) {
			b, err := os.ReadFile(tokenFile) //nolint:gosec // the kubelet's fixed mount path
			return strings.TrimSpace(string(b)), err
		},
	}, nil
}

type tokenReview struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		Token     string   `json:"token"`
		Audiences []string `json:"audiences"`
	} `json:"spec"`
	Status struct {
		Authenticated bool `json:"authenticated"`
		User          struct {
			Username string `json:"username"`
		} `json:"user"`
		Audiences []string `json:"audiences"`
		Error     string   `json:"error"`
	} `json:"status"`
}

func (tr *TokenReview) Review(ctx context.Context, token string) (string, error) {
	req := tokenReview{APIVersion: "authentication.k8s.io/v1", Kind: "TokenReview"}
	req.Spec.Token, req.Spec.Audiences = token, []string{tr.Audience}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	credential, err := tr.Credential()
	if err != nil {
		return "", fmt.Errorf("worker: the API's own token: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tr.URL, bytes.NewReader(body)) //nolint:gosec // URL is the cluster's API server, from the pod's environment
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+credential)
	resp, err := tr.Client.Do(httpReq) //nolint:gosec // as above
	if err != nil {
		return "", fmt.Errorf("worker: TokenReview: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("worker: TokenReview answered %s", resp.Status)
	}
	var got tokenReview
	if err := kit.Decode(resp.Body, reviewBodyBytes, &got); err != nil {
		return "", fmt.Errorf("worker: TokenReview: %w", err)
	}
	if !got.Status.Authenticated || !slices.Contains(got.Status.Audiences, tr.Audience) {
		return "", fmt.Errorf("%w: %s", ErrRefused, got.Status.Error)
	}
	return got.Status.User.Username, nil
}
