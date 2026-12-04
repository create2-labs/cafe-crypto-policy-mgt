package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/api"
	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/cpmroutes"
)

// §7.4 rules 1-3: the wrapper limits every request body and refuses with the structured envelope.
func TestWithRequestBodyLimit(t *testing.T) {
	atLimit := strings.Repeat("a", int(maxRequestBodyBytes))
	oversize := strings.Repeat("a", int(maxRequestBodyBytes)+1)
	cases := []struct {
		name       string
		method     string
		body       io.Reader
		length     int64
		wantStatus int
		wantCode   string
		wantNext   bool
	}{
		{name: "body of exactly the limit passes", method: http.MethodPost, body: strings.NewReader(atLimit), length: maxRequestBodyBytes, wantStatus: http.StatusOK, wantNext: true},
		{name: "oversize body with Content-Length is refused", method: http.MethodPost, body: strings.NewReader(oversize), length: maxRequestBodyBytes + 1, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "REQUEST_BODY_TOO_LARGE"},
		{name: "oversize chunked body is refused", method: http.MethodPost, body: strings.NewReader(oversize), length: -1, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "REQUEST_BODY_TOO_LARGE"},
		{name: "reader error before EOF is unreadable", method: http.MethodPost, body: io.MultiReader(strings.NewReader("{"), iotest.ErrReader(errors.New("connection reset"))), length: -1, wantStatus: http.StatusBadRequest, wantCode: "REQUEST_BODY_UNREADABLE"},
		{name: "GET with no body passes", method: http.MethodGet, body: http.NoBody, wantStatus: http.StatusOK, wantNext: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			var gotBody []byte
			var gotLength int64
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				gotBody, _ = io.ReadAll(r.Body)
				gotLength = r.ContentLength
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(tc.method, "/policies", tc.body)
			req.ContentLength = tc.length
			res := httptest.NewRecorder()
			withRequestBodyLimit(next, newAuthObservability()).ServeHTTP(res, req)
			if res.Code != tc.wantStatus || called != tc.wantNext {
				t.Fatalf("want status %d next=%v, got %d next=%v body=%s", tc.wantStatus, tc.wantNext, res.Code, called, res.Body.String())
			}
			if tc.wantNext {
				if tc.method == http.MethodPost && (!bytes.Equal(gotBody, []byte(atLimit)) || gotLength != int64(len(gotBody))) {
					t.Fatalf("next must read the same bytes and matching ContentLength, got %d bytes length=%d", len(gotBody), gotLength)
				}
				return
			}
			var env struct {
				Code      string         `json:"code"`
				Message   string         `json:"message"`
				RequestID string         `json:"request_id"`
				Details   map[string]any `json:"details"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode envelope: %v body=%s", err, res.Body.String())
			}
			if env.Code != tc.wantCode || env.RequestID == "" || env.Details == nil {
				t.Fatalf("want code %q with request_id and details, got %+v", tc.wantCode, env)
			}
		})
	}
}

// §7.4 rule 1: the wrapper is outermost, so an oversize body is refused before authentication.
func TestHandlerRefusesOversizeBodyBeforeAuthentication(t *testing.T) {
	var validations atomic.Int32
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		validations.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(introspect.Close)
	store, err := api.LoadReadStore(api.ReadStoreOptions{
		CryptoPolicyPaths:     []string{filepath.Join("..", "domain", "policy", "testdata", "crypto_policy_pq_account_validation_v1.json")},
		ProviderManifestPaths: []string{filepath.Join("..", "domain", "provider", "testdata", "provider_manifest_nicetry_v0_1.json")},
	})
	if err != nil {
		t.Fatalf("LoadReadStore: %v", err)
	}
	h, err := testHandler(store, nil, authConfig{Required: true, SessionValidationURL: introspect.URL, SessionValidationTimeoutSec: 1, ClockSkewSec: 30})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	oversize := `{"scan_id":"` + strings.Repeat("a", int(maxRequestBodyBytes)) + `"}`

	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(oversize))
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusRequestEntityTooLarge || validations.Load() != 0 {
		t.Fatalf("want 413 without session validation, got %d validations=%d body=%s", res.Code, validations.Load(), res.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesAssessmentRequest, strings.NewReader(oversize))
	req.Header.Set("Authorization", "Bearer "+mustToken(t, "u1"))
	res = httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusRequestEntityTooLarge || !strings.Contains(res.Body.String(), "REQUEST_BODY_TOO_LARGE") || validations.Load() != 0 {
		t.Fatalf("want 413 REQUEST_BODY_TOO_LARGE with a valid token, got %d body=%s", res.Code, res.Body.String())
	}
}
