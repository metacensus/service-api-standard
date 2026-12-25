package worker

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTokenReview_Review(t *testing.T) {
	const audience = "service-api-standard"
	cases := []struct {
		name      string
		status    int
		review    string // the status the cluster answers
		wantUser  string
		wantRefus bool
	}{
		{"success - authenticated for the audience", http.StatusCreated, `{"authenticated":true,"user":{"username":"system:serviceaccount:staging:stats-agent"},"audiences":["service-api-standard"]}`, "system:serviceaccount:staging:stats-agent", false},
		{"error - authenticated for another audience", http.StatusCreated, `{"authenticated":true,"user":{"username":"system:serviceaccount:staging:stats-agent"},"audiences":["https://kubernetes.default.svc"]}`, "", true},
		{"error - not authenticated", http.StatusCreated, `{"authenticated":false,"error":"token expired"}`, "", true},
		{"error - the API may not review tokens", http.StatusForbidden, `{}`, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got tokenReview
			var bearer string
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bearer = r.Header.Get("Authorization")
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode the review request: %v", err)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"TokenReview","status":` + tc.review + `}`))
			}))
			t.Cleanup(ts.Close)
			tr := &TokenReview{URL: ts.URL, Audience: audience, Client: ts.Client(), Credential: func() (string, error) { return "api-token", nil }}
			user, err := tr.Review(t.Context(), "worker-token")
			if user != tc.wantUser || errors.Is(err, ErrRefused) != tc.wantRefus || (tc.wantUser == "") == (err == nil) {
				t.Errorf("Review = %q, %v, want %q, refused %v", user, err, tc.wantUser, tc.wantRefus)
			}
			if bearer != "Bearer api-token" || got.Spec.Token != "worker-token" || len(got.Spec.Audiences) != 1 || got.Spec.Audiences[0] != audience {
				t.Errorf("request = %q %+v, want the API's own token, the worker's, and the audience", bearer, got.Spec)
			}
		})
	}
}
