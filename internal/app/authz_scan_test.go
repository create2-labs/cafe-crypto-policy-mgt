package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/authz"
	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/cpmroutes"
)

func TestExtractScanIDsForAuthorization(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"scan-123","policy_context":{"scan_id":"scan-123"}}`))
	scanIDs, authErr, status := extractScanIDsForAuthorization(req)
	if authErr.Code != "" || status != http.StatusOK {
		t.Fatalf("expected no error, got code=%q status=%d", authErr.Code, status)
	}
	if len(scanIDs) != 1 || scanIDs[0] != "scan-123" {
		t.Fatalf("expected [scan-123], got %#v", scanIDs)
	}
	// Body must remain readable by downstream handler.
	var payload map[string]any
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		t.Fatalf("expected restored body, decode failed: %v", err)
	}
}

type extractScanIDsCase struct {
	name    string
	body    string
	want    []string
	wantErr bool
	// wantCode and wantReason are checked when set (§7.3).
	wantCode   string
	wantReason string
}

// foldedScanIDKey returns "scan_id" with its first letter replaced by a non-ASCII rune
// whose Unicode simple fold is that letter.
func foldedScanIDKey(t *testing.T) string {
	t.Helper()
	for r := unicode.SimpleFold('s'); r != 's'; r = unicode.SimpleFold(r) {
		if r > unicode.MaxASCII {
			return string(r) + "can_id"
		}
	}
	t.Fatal("no non-ASCII fold of s")
	return ""
}

func TestExtractScanIDsForAuthorizationVariants(t *testing.T) {
	cases := []extractScanIDsCase{
		{name: "top-level scan_id", body: `{"scan_id":"scan-1"}`, want: []string{"scan-1"}},
		{name: "no scan id", body: `{"name":"x"}`, want: nil},
		{name: "empty string scan_id ignored", body: `{"scan_id":"","id":"pol-1","payload":{}}`, want: nil},
		{name: "mismatch top vs policy_context scan_id", body: `{"scan_id":"scan-a","policy_context":{"scan_id":"scan-b"}}`, wantErr: true},
		{name: "malformed scan_id type", body: `{"scan_id":42}`, wantErr: true},
		// §7.3 rule 2
		{name: "folded key alone", body: `{"Scan_Id":"scan-1"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_not_exact"},
		{name: "exact and folded key", body: `{"scan_id":"scan-1","SCAN_ID":"scan-2"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_not_exact"},
		{name: "folded key in policy_context", body: `{"policy_context":{"Scan_ID":"scan-1"}}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_not_exact"},
		{name: "non-ASCII folded key", body: `{"` + foldedScanIDKey(t) + `":"scan-1"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_not_exact"},
		{name: "escaped folded key", body: `{"\u0053can_id":"scan-1"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_not_exact"},
		// §7.3 rule 1
		{name: "two JSON objects", body: `{"scan_id":"a"}{"scan_id":"b"}`, wantErr: true, wantCode: "AUTHZ_SCAN_PAYLOAD_READ_FAILED", wantReason: "scan_payload_not_json_object"},
		{name: "JSON array", body: `[{"scan_id":"a"}]`, wantErr: true, wantCode: "AUTHZ_SCAN_PAYLOAD_READ_FAILED", wantReason: "scan_payload_not_json_object"},
		{name: "whitespace only body", body: " \n\t", wantErr: true, wantCode: "AUTHZ_SCAN_PAYLOAD_READ_FAILED", wantReason: "scan_payload_not_json_object"},
		// accepted
		// Design change (§7.3 rule 3): a repeated exact scan_id is refused; it no longer keeps the last value.
		{name: "folded and repeated: folded reason wins", body: `{"Scan_Id":"scan-3","scan_id":"scan-1","scan_id":"scan-2"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_not_exact"},
		{name: "repeated scan_id two values", body: `{"scan_id":"scan-1","scan_id":"scan-2"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_repeated"},
		{name: "repeated scan_id same value", body: `{"scan_id":"scan-1","scan_id":"scan-1"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_repeated"},
		{name: "repeated scan_id value then null", body: `{"scan_id":"victim-scan","scan_id":null}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_repeated"},
		{name: "repeated scan_id null then value", body: `{"scan_id":null,"scan_id":"scan-1"}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_repeated"},
		{name: "repeated scan_id escaped second key", body: `{"scan_id":"scan-1","scan\u005fid":null}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_repeated"},
		{name: "repeated scan_id in policy_context", body: `{"policy_context":{"scan_id":"victim-scan","scan_id":null}}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "scan_id_key_repeated"},
		{name: "repeated policy_context object then object", body: `{"policy_context":{"scan_id":"victim-scan"},"policy_context":{"wallet_type":"eoa"}}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "policy_context_key_repeated"},
		{name: "repeated policy_context object then null", body: `{"policy_context":{"scan_id":"victim-scan"},"policy_context":null}`, wantErr: true, wantCode: "AUTHZ_SCAN_ID_MALFORMED", wantReason: "policy_context_key_repeated"},
		{name: "one scan_id at each level", body: `{"scan_id":"scan-1","policy_context":{"scan_id":"scan-1"}}`, want: []string{"scan-1"}},
		{name: "repetition inside payload is not checked", body: `{"payload":{"scan_id":"a","scan_id":"b"}}`, want: nil},
		{name: "lone null scan_id no binding", body: `{"scan_id":null}`, want: nil},
		{name: "scanid is no binding", body: `{"scanid":"x"}`, want: nil},
		{name: "scan-id is no binding", body: `{"scan-id":"x"}`, want: nil},
		{name: "null body no binding", body: `null`, want: nil},
		{name: "empty body no binding", body: ``, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertExtractScanIDsForAuthorization(t, tc)
		})
	}
}

func assertExtractScanIDsForAuthorization(t *testing.T, tc extractScanIDsCase) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(tc.body))
	scanIDs, authErr, status := extractScanIDsForAuthorization(req)
	if tc.wantErr {
		if authErr.Code == "" || status != http.StatusBadRequest {
			t.Fatalf("expected 400 with error, got code=%q status=%d ids=%#v", authErr.Code, status, scanIDs)
		}
		if tc.wantCode != "" && authErr.Code != tc.wantCode {
			t.Fatalf("expected code %q, got %q", tc.wantCode, authErr.Code)
		}
		if tc.wantReason != "" && authErr.Details["reason"] != tc.wantReason {
			t.Fatalf("expected reason %q, got %#v", tc.wantReason, authErr.Details["reason"])
		}
		return
	}
	if authErr.Code != "" || status != http.StatusOK {
		t.Fatalf("expected no error, got code=%q status=%d", authErr.Code, status)
	}
	if len(tc.want) != len(scanIDs) {
		t.Fatalf("expected ids %#v, got %#v", tc.want, scanIDs)
	}
	for i := range tc.want {
		if tc.want[i] != scanIDs[i] {
			t.Fatalf("expected ids %#v, got %#v", tc.want, scanIDs)
		}
	}
}

func TestExtractScanIDsForAuthorizationPoliciesPostUsesScanID(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, cpmroutes.Policies, strings.NewReader(
		`{"wallet_address":"0xee387b44819eb54d7fff026a18229421738a8a24","chain_id":1,"scan_id":"550e8400-e29b-41d4-a716-446655440000","payload":{}}`,
	))
	scanIDs, authErr, status := extractScanIDsForAuthorization(req)
	if authErr.Code != "" || status != http.StatusOK {
		t.Fatalf("expected no scan auth error, got code=%q status=%d", authErr.Code, status)
	}
	if len(scanIDs) != 1 {
		t.Fatalf("expected scan id from persist body, got %#v", scanIDs)
	}
}

func TestExtractScanIDsForAuthorizationGETPolicies(t *testing.T) {
	scan := "550e8400-e29b-41d4-a716-446655440000"
	req := httptest.NewRequest(http.MethodGet, cpmroutes.Policies+"?scan_id="+scan, nil)
	ids, authErr, status := extractScanIDsForAuthorization(req)
	if authErr.Code != "" || status != http.StatusOK {
		t.Fatalf("expected ok, got code=%q status=%d", authErr.Code, status)
	}
	if len(ids) != 1 || ids[0] != strings.ToLower(scan) {
		t.Fatalf("expected normalized scan id, got %#v", ids)
	}

	reqBoth := httptest.NewRequest(http.MethodGet, cpmroutes.Policies+"?id=a&scan_id="+scan, nil)
	_, ae2, st2 := extractScanIDsForAuthorization(reqBoth)
	if ae2.Code == "" || st2 != http.StatusBadRequest {
		t.Fatalf("expected 400 conflict, got code=%q status=%d", ae2.Code, st2)
	}
}

func scanAuthzMappingHandler(gotUserID, gotTenantID *atomic.Value) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		gotUserID.Store(r.Header.Get("X-User-Id"))
		gotTenantID.Store(r.Header.Get("X-Tenant-Id"))
		switch {
		case strings.Contains(r.URL.Path, "allow"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"allowed":true}`))
		case strings.Contains(r.URL.Path, "deny"):
			w.WriteHeader(http.StatusForbidden)
		case strings.Contains(r.URL.Path, "notfound"):
			w.WriteHeader(http.StatusNotFound)
		case strings.Contains(r.URL.Path, "bad200"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"allowed":false}`))
		case strings.Contains(r.URL.Path, "timeout"):
			time.Sleep(2 * time.Second)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
}

func TestAuthorizeScanAccessMappings(t *testing.T) {
	var gotUserID, gotTenantID atomic.Value
	server := httptest.NewServer(scanAuthzMappingHandler(&gotUserID, &gotTenantID))
	defer server.Close()

	cfg := authConfig{
		ScanAuthorizationURL:        server.URL,
		ScanAuthorizationTimeoutSec: 1,
	}
	principal := authz.Principal{UserID: "u1", Subject: "u1", TenantID: "tenant-a"}
	ctx := t.Context()

	cases := []struct {
		name       string
		scanID     string
		wantStatus int
		wantCode   bool // true when errPayload.Code must be non-empty
	}{
		{name: "allow", scanID: "allow", wantStatus: http.StatusOK},
		{name: "deny", scanID: "deny", wantStatus: http.StatusForbidden, wantCode: true},
		{name: "notfound", scanID: "notfound", wantStatus: http.StatusForbidden, wantCode: true},
		{name: "bad200", scanID: "bad200", wantStatus: http.StatusForbidden, wantCode: true},
		{name: "unavailable", scanID: "unavailable", wantStatus: http.StatusServiceUnavailable, wantCode: true},
		{name: "timeout", scanID: "timeout", wantStatus: http.StatusServiceUnavailable, wantCode: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errPayload, status, _ := authorizeScanAccess(ctx, principal, tc.scanID, cfg, "rid")
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d code=%q", status, tc.wantStatus, errPayload.Code)
			}
			if tc.wantCode && errPayload.Code == "" {
				t.Fatalf("expected non-empty error code, got status=%d", status)
			}
			if !tc.wantCode && errPayload.Code != "" {
				t.Fatalf("expected no error code, got %q status=%d", errPayload.Code, status)
			}
		})
	}
	if gotUserID.Load() != "u1" || gotTenantID.Load() != "tenant-a" {
		t.Fatalf("expected principal-derived headers, got user=%v tenant=%v", gotUserID.Load(), gotTenantID.Load())
	}
}

func TestWithAuthenticationAllowsRequestWhenScanAuthzAllowed(t *testing.T) {
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer introspect.Close()

	authzServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer authzServer.Close()

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	handler, err := withAuthentication(next, authConfig{
		Required:                    true,
		SessionValidationURL:        introspect.URL,
		SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL:        authzServer.URL,
		ScanAuthorizationTimeoutSec: 1,
		ClockSkewSec:                30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{
		"user_id": "u1",
		"email":   "u@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"scan-123","crypto_policy_id":"cpm_pq_account_validation_v1","policy_context":{"scan_id":"scan-123","wallet_type":"EOA","current_pq_posture":"classical_only","chain_ids":[1],"scanned_at":"2026-01-01T00:00:00Z"}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-User-Id", "fake-client-header")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%s", res.Code, res.Body.String())
	}
	if !called {
		t.Fatalf("expected next handler to be called")
	}
}

func TestWithAuthentication_RDP6_W2AllowsLatestCompletedEvenIfNewestRowFailed(t *testing.T) {
	const latestScanID = "705c9704-9428-45e0-882d-fae4cb9d2a0b"
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer introspect.Close()
	authzServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer authzServer.Close()
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/discovery/v1/wallets/scans/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"scan_id":"` + latestScanID + `","status":"completed","result":{"target_address":"0xabc","account_type":"eoa"}}`))
		case r.URL.Path == "/discovery/v1/wallets/scans" && r.URL.Query().Get("latest") == "true":
			// Newest row may be failed/pending; W2 only requires latest completed.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"items":[{"scan_id":"` + latestScanID + `","status":"completed"}],"total":1,"limit":1,"offset":0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer discovery.Close()
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	handler, err := withAuthentication(next, authConfig{
		Required:                    true,
		SessionValidationURL:        introspect.URL,
		SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL:        authzServer.URL,
		ScanAuthorizationTimeoutSec: 1,
		DiscoveryHTTPBaseURL:        discovery.URL,
		DiscoveryHTTPTimeoutSec:     1,
		ClockSkewSec:                30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{
		"user_id": "u1",
		"email":   "u@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"`+latestScanID+`","crypto_policy_id":"cpm_pq_account_validation_v1","policy_context":{"scan_id":"`+latestScanID+`","wallet_type":"EOA","current_pq_posture":"classical_only","chain_ids":[1],"scanned_at":"2026-01-01T00:00:00Z"}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("want 200 explore on latest completed (W2), got %d body=%s", res.Code, res.Body.String())
	}
	if !called {
		t.Fatalf("expected next handler to be called")
	}
}

func TestWithAuthentication_RDP6_W2RejectsHistoricalScanID(t *testing.T) {
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer introspect.Close()
	authzServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer authzServer.Close()
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/discovery/v1/wallets/scans/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","status":"completed","result":{"target_address":"0xabc"}}`))
		case r.URL.Path == "/discovery/v1/wallets/scans" && r.URL.Query().Get("latest") == "true":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"items":[{"scan_id":"11111111-1111-4111-8111-111111111111","status":"completed"}],"total":1,"limit":1,"offset":0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer discovery.Close()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler, err := withAuthentication(next, authConfig{
		Required:                    true,
		SessionValidationURL:        introspect.URL,
		SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL:        authzServer.URL,
		ScanAuthorizationTimeoutSec: 1,
		DiscoveryHTTPBaseURL:        discovery.URL,
		DiscoveryHTTPTimeoutSec:     1,
		ClockSkewSec:                30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{
		"user_id": "u1",
		"email":   "u@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","policy_context":{"wallet_address":"0xabc","wallet_type":"eoa","chain_ids":[1]}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusUnprocessableEntity || !strings.Contains(res.Body.String(), "SCAN_NOT_LATEST") {
		t.Fatalf("want 422 SCAN_NOT_LATEST, got %d body=%s", res.Code, res.Body.String())
	}
}

func TestWithAuthentication_RDP6_ExploreDiscoveryUnavailable(t *testing.T) {
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer introspect.Close()
	authzServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer authzServer.Close()
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/discovery/v1/wallets/scans/") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","status":"completed","result":{"target_address":"0xabc"}}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer discovery.Close()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler, err := withAuthentication(next, authConfig{
		Required:                    true,
		SessionValidationURL:        introspect.URL,
		SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL:        authzServer.URL,
		ScanAuthorizationTimeoutSec: 1,
		DiscoveryHTTPBaseURL:        discovery.URL,
		DiscoveryHTTPTimeoutSec:     1,
		ClockSkewSec:                30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{
		"user_id": "u1",
		"email":   "u@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","policy_context":{"wallet_address":"0xabc","wallet_type":"eoa","chain_ids":[1]}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusServiceUnavailable || !strings.Contains(res.Body.String(), "DISCOVERY_UNAVAILABLE") {
		t.Fatalf("want 503 DISCOVERY_UNAVAILABLE, got %d body=%s", res.Code, res.Body.String())
	}
}

func TestWithAuthentication_IMM10_ExploreRejectsTLSScanIDAsNotFound(t *testing.T) {
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer introspect.Close()
	authzServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer authzServer.Close()
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/discovery/v1/wallets/scans/") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","scan_family":"tls","status":"completed","result":{"target_address":"https://example.com"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer discovery.Close()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler, err := withAuthentication(next, authConfig{
		Required:                    true,
		SessionValidationURL:        introspect.URL,
		SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL:        authzServer.URL,
		ScanAuthorizationTimeoutSec: 1,
		DiscoveryHTTPBaseURL:        discovery.URL,
		DiscoveryHTTPTimeoutSec:     1,
		ClockSkewSec:                30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{
		"user_id": "u1",
		"email":   "u@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","crypto_policy_id":"cpm_pq_account_validation_v1","policy_context":{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","wallet_type":"EOA","current_pq_posture":"classical_only","chain_ids":[1],"scanned_at":"2026-01-01T00:00:00Z"}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusNotFound || !strings.Contains(res.Body.String(), `"error":"not_found"`) {
		t.Fatalf("want 404 not_found, got %d body=%s", res.Code, res.Body.String())
	}
}

func TestWithAuthentication_IMM10_PersistRejectsTLSScanIDAsNotFound(t *testing.T) {
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer introspect.Close()
	authzServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer authzServer.Close()
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/discovery/v1/wallets/scans/") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","scan_family":"tls","status":"completed","result":{"target_address":"https://example.com"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer discovery.Close()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler, err := withAuthentication(next, authConfig{
		Required:                    true,
		SessionValidationURL:        introspect.URL,
		SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL:        authzServer.URL,
		ScanAuthorizationTimeoutSec: 1,
		DiscoveryHTTPBaseURL:        discovery.URL,
		DiscoveryHTTPTimeoutSec:     1,
		ClockSkewSec:                30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{
		"user_id": "u1",
		"email":   "u@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"705c9704-9428-45e0-882d-fae4cb9d2a0b","policy_context":{"wallet_address":"0xabc","wallet_type":"eoa","chain_ids":[1]}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusNotFound || !strings.Contains(res.Body.String(), `"error":"not_found"`) {
		t.Fatalf("want 404 not_found, got %d body=%s", res.Code, res.Body.String())
	}
}

// exploreWithScanDetail runs an explore bound to a scan through withAuthentication; the Discovery stub serves
// the given result JSON and latestID as the latest completed scan.
func exploreWithScanDetail(t *testing.T, resultJSON, latestID string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	const scanID = "705c9704-9428-45e0-882d-fae4cb9d2a0b"
	ok := func(body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	}
	introspect, authzServer := ok(`{"accepted":true}`), ok(`{"allowed":true}`)
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/discovery/v1/wallets/scans/") {
			_, _ = w.Write([]byte(`{"scan_id":"` + scanID + `","status":"completed","result":` + resultJSON + `}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"scan_id":"` + latestID + `","status":"completed"}],"total":1,"limit":1,"offset":0}`))
	}))
	t.Cleanup(func() { introspect.Close(); authzServer.Close(); discovery.Close() })
	called := false
	handler, err := withAuthentication(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}), authConfig{
		Required: true, SessionValidationURL: introspect.URL, SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL: authzServer.URL, ScanAuthorizationTimeoutSec: 1,
		DiscoveryHTTPBaseURL: discovery.URL, DiscoveryHTTPTimeoutSec: 1, ClockSkewSec: 30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{"user_id": "u1", "email": "u@example.com", "exp": time.Now().Add(time.Hour).Unix()}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, cpmroutes.PoliciesDecisionsExplore, strings.NewReader(`{"scan_id":"`+scanID+`","policy_context":{"wallet_address":"0xabc","wallet_type":"eoa","chain_ids":[1]}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res, called
}

// CA1.4: explore bound to a non-eoa scan is refused with 422 ADDRESS_NOT_EOA; next is not called (§7.1 rule 3).
func TestWithAuthentication_ExploreRefusesNonEOAScan(t *testing.T) {
	for name, result := range map[string]string{
		"contract": `{"target_address":"0xabc","account_type":"contract"}`,
		"blank":    `{"target_address":"0xabc","account_type":"blank"}`,
		"absent":   `{"target_address":"0xabc"}`,
	} {
		t.Run(name, func(t *testing.T) {
			res, called := exploreWithScanDetail(t, result, "705c9704-9428-45e0-882d-fae4cb9d2a0b")
			assertAddressNotEOA(t, res.Code, res.Body.Bytes())
			if called {
				t.Fatalf("explore handler called for a non-eoa scan")
			}
		})
	}
}

// CA1.4: W2 is checked before eligibility; a stale contract scan gets SCAN_NOT_LATEST (§7.1 rule 3, OP-7.3 (a)).
func TestWithAuthentication_ExploreW2BeforeEligibility(t *testing.T) {
	res, called := exploreWithScanDetail(t, `{"target_address":"0xabc","account_type":"contract"}`, "11111111-1111-4111-8111-111111111111")
	if res.Code != http.StatusUnprocessableEntity || !strings.Contains(res.Body.String(), "SCAN_NOT_LATEST") || called {
		t.Fatalf("want 422 SCAN_NOT_LATEST, got %d body=%s called=%v", res.Code, res.Body.String(), called)
	}
}

// §7.3: the key rule matches what encoding/json does for the handlers' struct fields.
func TestScanIDKeyMatchingFollowsEncodingJSON(t *testing.T) {
	keys := []string{"scan_id", "SCAN_ID", "Scan_Id", foldedScanIDKey(t), "scanid", "scan-id", "scan_id "}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{key: "x"})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var wc walletChallengeRequest
			var pp policyPersistRequest
			if err := json.Unmarshal(body, &wc); err != nil {
				t.Fatalf("wallet challenge decode: %v", err)
			}
			if err := json.Unmarshal(body, &pp); err != nil {
				t.Fatalf("policy persist decode: %v", err)
			}
			want := key == "scan_id" || isFoldedScanIDKey(key)
			if got := wc.ScanID == "x"; got != want {
				t.Fatalf("walletChallengeRequest bound=%v, want %v", got, want)
			}
			if got := pp.ScanID == "x"; got != want {
				t.Fatalf("policyPersistRequest bound=%v, want %v", got, want)
			}
		})
	}
}

// §7.3 rules 1 and 2: an ambiguous body is refused before the handler and before scan authorization.
func TestWithAuthentication_AmbiguousScanBindingRefused(t *testing.T) {
	routes := []string{cpmroutes.PoliciesDecisionsExplore, cpmroutes.WalletChallenges, cpmroutes.Policies, cpmroutes.AcceptedProviderSnapshots}
	bodies := []struct{ name, body, code, reason string }{
		{"folded key alone", `{"Scan_Id":"scan-1"}`, "AUTHZ_SCAN_ID_MALFORMED", "scan_id_key_not_exact"},
		{"exact and folded key", `{"scan_id":"scan-1","SCAN_ID":"scan-2"}`, "AUTHZ_SCAN_ID_MALFORMED", "scan_id_key_not_exact"},
		{"two JSON objects", `{"scan_id":"scan-1"}{"scan_id":"scan-2"}`, "AUTHZ_SCAN_PAYLOAD_READ_FAILED", "scan_payload_not_json_object"},
		{"repeated scan_id with null", `{"scan_id":"victim-scan","scan_id":null}`, "AUTHZ_SCAN_ID_MALFORMED", "scan_id_key_repeated"},
		{"repeated scan_id in policy_context", `{"policy_context":{"scan_id":"victim-scan","scan_id":null}}`, "AUTHZ_SCAN_ID_MALFORMED", "scan_id_key_repeated"},
	}
	for _, route := range routes {
		for _, b := range bodies {
			t.Run(route+"/"+b.name, func(t *testing.T) {
				res, nextCalled, authzCalls := postAmbiguousScanBody(t, route, b.body)
				if res.Code != http.StatusBadRequest {
					t.Fatalf("expected 400, got %d body=%s", res.Code, res.Body.String())
				}
				var env authz.APIError
				if err := json.Unmarshal(res.Body.Bytes(), &env); err != nil {
					t.Fatalf("decode envelope: %v", err)
				}
				if env.Code != b.code || env.Details["reason"] != b.reason {
					t.Fatalf("expected %s/%s, got %s/%v", b.code, b.reason, env.Code, env.Details["reason"])
				}
				if nextCalled || authzCalls != 0 {
					t.Fatalf("next called=%v, scan authorization calls=%d", nextCalled, authzCalls)
				}
			})
		}
	}
}

func postAmbiguousScanBody(t *testing.T, route, body string) (*httptest.ResponseRecorder, bool, int32) {
	t.Helper()
	var authzCalls atomic.Int32
	introspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"accepted":true}`)) }))
	authzServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		authzCalls.Add(1)
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	t.Cleanup(func() { introspect.Close(); authzServer.Close() })
	nextCalled := false
	handler, err := withAuthentication(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	}), authConfig{
		Required: true, SessionValidationURL: introspect.URL, SessionValidationTimeoutSec: 1,
		ScanAuthorizationURL: authzServer.URL, ScanAuthorizationTimeoutSec: 1, ClockSkewSec: 30,
	})
	if err != nil {
		t.Fatalf("withAuthentication: %v", err)
	}
	token, err := makeTokenEnvelope(map[string]any{"user_id": "u1", "email": "u@example.com", "exp": time.Now().Add(time.Hour).Unix()}, []string{"EdDSA", "ML-DSA-65"})
	if err != nil {
		t.Fatalf("make token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res, nextCalled, authzCalls.Load()
}
