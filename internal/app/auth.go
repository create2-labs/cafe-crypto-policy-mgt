package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/api"
	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/authz"
	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/cpmroutes"
)

type authConfig struct {
	Required                      bool
	SessionValidationURL          string
	SessionValidationTimeoutSec   int
	SessionValidationServiceToken string
	ScanAuthorizationURL          string
	ScanAuthorizationTimeoutSec   int
	ScanAuthorizationServiceToken string
	ClockSkewSec                  int
	Observability                 *authObservability
	// DiscoveryHTTPBaseURL is the Discovery service origin (e.g. http://discovery:8080) for
	// GET /discovery/v1/wallets/scans/{scan_id} during POST …/policies/assessment/request (PR13g).
	DiscoveryHTTPBaseURL    string
	DiscoveryHTTPTimeoutSec int
	// AssessmentNATSPublish publishes the policy.assessment.requested payload; nil → 503 on the route.
	AssessmentNATSPublish func(ctx context.Context, subject string, payload []byte) error
	// WalletAuthDomain is embedded in canonical wallet authorization messages (CP-PERSIST §12).
	WalletAuthDomain string
}

type routeSpec struct {
	Method string
	Path   string
	Class  string
}

var routeInventory = buildRouteInventory()

func buildRouteInventory() []routeSpec {
	routes := []routeSpec{
		{Method: http.MethodGet, Path: cpmroutes.Healthz, Class: authz.RouteClassPublicHealth},
		{Method: http.MethodGet, Path: cpmroutes.Metrics, Class: authz.RouteClassPublicHealth},
		{Method: http.MethodGet, Path: cpmroutes.Version, Class: authz.RouteClassPublicHealth},
	}
	for _, ar := range cpmroutes.AuthenticatedRoutes() {
		routes = append(routes, routeSpec{Method: ar.Method, Path: ar.Path, Class: authz.RouteClassAuthenticated})
	}
	return routes
}

type principalContextKey struct{}

func principalFromContext(ctx context.Context) (authz.Principal, bool) {
	value := ctx.Value(principalContextKey{})
	p, ok := value.(authz.Principal)
	return p, ok
}

func withAuthentication(next http.Handler, cfg authConfig) (http.Handler, error) {
	if err := validateRouteInventory(routeInventory); err != nil {
		return nil, err
	}
	if !cfg.Required {
		return next, nil
	}
	if strings.TrimSpace(cfg.SessionValidationURL) == "" {
		return nil, fmt.Errorf("auth required but session validation URL is not configured")
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obs := cfg.Observability
		if obs == nil {
			obs = newAuthObservability()
		}
		requestID := obs.ensureRequestID(w, r)
		class := classifyRoute(r.Method, r.URL.Path)
		if class == authz.RouteClassPublicHealth {
			next.ServeHTTP(w, r)
			return
		}
		if class == authz.RouteClassDeprecatedDisabled {
			obs.writeAuthError(w, r, http.StatusNotFound, "AUTH_ROUTE_NOT_ENABLED", "route is not enabled", map[string]any{})
			return
		}
		principal, authErr, status, reason := authenticateBearerToken(r, cfg, requestID)
		if authErr.Code != "" {
			outcome := authOutcomeDenied
			if status == http.StatusServiceUnavailable {
				outcome = authOutcomeUnavailable
			}
			obs.recordDecision(r, requestID, authCategoryAuthn, outcome, authErr.Code, reason, "", "")
			obs.writeAuthError(w, r, status, authErr.Code, authErr.Message, authErr.Details)
			return
		}
		routeScanIDs, scanErr, scanStatus := extractScanIDsForAuthorization(r)
		if scanErr.Code != "" {
			obs.recordDecision(r, requestID, authCategoryScanAuth, "malformed", scanErr.Code, authReasonScanIDMalformed, principal.UserID, principal.TenantID)
			obs.writeAuthError(w, r, scanStatus, scanErr.Code, scanErr.Message, scanErr.Details)
			return
		}
		for _, routeScanID := range routeScanIDs {
			if scanAuthErr, scanAuthStatus, scanReason := authorizeScanAccess(r.Context(), principal, routeScanID, cfg, requestID); scanAuthErr.Code != "" {
				outcome := authOutcomeDenied
				if scanAuthStatus == http.StatusServiceUnavailable {
					outcome = authOutcomeUnavailable
				}
				obs.recordDecision(r, requestID, authCategoryScanAuth, outcome, scanAuthErr.Code, scanReason, principal.UserID, principal.TenantID)
				if scanAuthErr.Code == authCodeScanForbidden {
					obs.audit.RecordAuthEvent(authAuditEvent{
						Category:  authCategoryScanAuth,
						Outcome:   authOutcomeDenied,
						Code:      authCodeScanForbidden,
						RequestID: requestID,
						Route:     class,
						Method:    r.Method,
						UserID:    principal.UserID,
						TenantID:  principal.TenantID,
					})
				}
				obs.writeAuthError(w, r, scanAuthStatus, scanAuthErr.Code, scanAuthErr.Message, scanAuthErr.Details)
				return
			}
			obs.recordDecision(r, requestID, authCategoryScanAuth, "allowed", authCodeOK, "scan_access_allowed", principal.UserID, principal.TenantID)
		}
		if immErr, immStatus := enforceScanImmutabilityGuards(r.Context(), r, cfg, requestID); immErr != nil {
			writeJSON(w, immStatus, map[string]any{
				jsonKeyError:   immErr.code,
				jsonKeyMessage: immErr.message,
			})
			return
		}
		obs.recordDecision(r, requestID, authCategoryAuthn, "allowed", authCodeOK, "session_validated", principal.UserID, principal.TenantID)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalContextKey{}, principal)))
	}), nil
}

type immutabilityGuardError struct {
	code    string
	message string
}

var (
	errDiscoveryScanNotFound  = errors.New("discovery scan not found")
	errDiscoveryScanNotWallet = errors.New("discovery scan is not wallet")
)

func enforceScanImmutabilityGuards(ctx context.Context, r *http.Request, cfg authConfig, requestID string) (*immutabilityGuardError, int) {
	if r == nil {
		return nil, http.StatusOK
	}
	if !isImmutabilityGuardRoute(r) {
		return nil, http.StatusOK
	}
	scanIDs, scanErr, status := extractScanIDsForAuthorization(r)
	if scanErr.Code != "" || len(scanIDs) == 0 {
		return nil, status
	}
	requestedScanID, err := NormalizeDiscoveryScanID(scanIDs[0])
	if err != nil {
		return nil, http.StatusOK
	}
	// RD-P6: explore uses the same W2 helper as challenge/persist (422 SCAN_NOT_LATEST /
	// 503 DISCOVERY_UNAVAILABLE). Resolve owner-scoped address from Discovery scan detail
	// first (404 if unknown / non-wallet), then require latest completed.
	if strings.TrimSpace(cfg.DiscoveryHTTPBaseURL) == "" {
		return &immutabilityGuardError{
			code:    walletAuthCodeDiscoveryUnavailable,
			message: "discovery is unavailable",
		}, http.StatusServiceUnavailable
	}
	authz := r.Header.Get("Authorization")
	targetAddress, detailJSON, derr := fetchWalletTargetAddressForScan(ctx, cfg, authz, requestID, requestedScanID)
	if derr != nil {
		switch {
		case errors.Is(derr, errDiscoveryScanNotFound), errors.Is(derr, errDiscoveryScanNotWallet):
			return &immutabilityGuardError{
				code:    errCodeNotFound,
				message: errMsgScanNotFound,
			}, http.StatusNotFound
		}
		return &immutabilityGuardError{
			code:    walletAuthCodeDiscoveryUnavailable,
			message: "discovery is unavailable",
		}, http.StatusServiceUnavailable
	}
	if targetAddress == "" {
		return &immutabilityGuardError{
			code:    "SCAN_ID_NOT_WALLET_TARGET",
			message: "scan_id is not a wallet target",
		}, http.StatusBadRequest
	}
	if w2Err := ensureOwnerScopedW2(ctx, r, cfg, requestID, targetAddress, requestedScanID); w2Err != nil {
		return &immutabilityGuardError{
			code:    w2Err.code,
			message: w2Err.message,
		}, w2Err.status
	}
	if eoaErr := api.EnsureWalletScanDetailEOA(detailJSON); eoaErr != nil {
		if errors.Is(eoaErr, api.ErrWalletScanDetailNotEOA) {
			return &immutabilityGuardError{
				code:    errCodeAddressNotEOA,
				message: errMsgAddressNotEOA,
			}, http.StatusUnprocessableEntity
		}
		return &immutabilityGuardError{
			code:    walletAuthCodeDiscoveryUnavailable,
			message: "discovery is unavailable",
		}, http.StatusServiceUnavailable
	}
	return nil, http.StatusOK
}

func isImmutabilityGuardRoute(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	// RD-P6: explore shares owner-scoped W2 with challenge/persist (in-route helpers).
	// Challenge + persist call ensureOwnerScopedW2 directly; explore goes through this guard
	// so scan detail → address resolution stays centralized with authz middleware.
	return r.URL.Path == cpmroutes.PoliciesDecisionsExplore
}

type walletScanListItem struct {
	ScanID string `json:"scan_id"`
	Status string `json:"status"`
}

type walletScanListEnvelope struct {
	Items []walletScanListItem `json:"items"`
	Total int                  `json:"total"`
	Limit int                  `json:"limit"`
}

func fetchWalletTargetAddressForScan(ctx context.Context, cfg authConfig, authorization, requestID, scanID string) (string, []byte, error) {
	detailJSON, st, err := fetchDiscoveryWalletScanDetail(ctx, cfg, authorization, requestID, scanID)
	if err != nil {
		return "", nil, err
	}
	if st == http.StatusNotFound {
		return "", nil, errDiscoveryScanNotFound
	}
	if st != http.StatusOK {
		return "", nil, fmt.Errorf("discovery wallet scan detail returned %d", st)
	}
	addr, err := targetAddressFromWalletScanDetailJSON(detailJSON)
	if err != nil {
		return "", nil, err
	}
	return addr, detailJSON, nil
}

func fetchWalletLatestCompletedScanID(ctx context.Context, cfg authConfig, authorization, requestID, targetAddress string) (string, error) {
	list, err := fetchWalletScanList(ctx, cfg, authorization, requestID, targetAddress, map[string]string{
		"latest": "true",
	})
	if err != nil {
		return "", err
	}
	if len(list.Items) == 0 {
		return "", nil
	}
	return strings.TrimSpace(list.Items[0].ScanID), nil
}

func fetchWalletScanList(ctx context.Context, cfg authConfig, authorization, requestID, targetAddress string, extra map[string]string) (walletScanListEnvelope, error) {
	timeout := cfg.DiscoveryHTTPTimeoutSec
	if timeout <= 0 {
		timeout = 5
	}
	base := strings.TrimSuffix(strings.TrimSpace(cfg.DiscoveryHTTPBaseURL), "/")
	u, err := url.Parse(base + "/discovery/v1/wallets/scans")
	if err != nil {
		return walletScanListEnvelope{}, err
	}
	q := u.Query()
	q.Set("address", strings.TrimSpace(targetAddress))
	for k, v := range extra {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return walletScanListEnvelope{}, err
	}
	if strings.TrimSpace(authorization) != "" {
		req.Header.Set("Authorization", authorization)
	}
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	client := &http.Client{Timeout: time.Duration(timeout) * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return walletScanListEnvelope{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return walletScanListEnvelope{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return walletScanListEnvelope{}, fmt.Errorf("discovery wallet scans list returned %d", resp.StatusCode)
	}
	var envelope walletScanListEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return walletScanListEnvelope{}, err
	}
	if envelope.Total == 0 && len(envelope.Items) == 1 {
		envelope.Total = 1
	}
	if envelope.Limit == 0 && qHasLimit(extra) {
		if parsedLimit, perr := strconv.Atoi(extra["limit"]); perr == nil {
			envelope.Limit = parsedLimit
		}
	}
	return envelope, nil
}

func qHasLimit(extra map[string]string) bool {
	if extra == nil {
		return false
	}
	_, ok := extra["limit"]
	return ok
}

func validateRouteInventory(routes []routeSpec) error {
	seen := make(map[string]struct{}, len(routes))
	for _, route := range routes {
		if route.Method == "" || route.Path == "" {
			return fmt.Errorf("route inventory has empty method/path: %+v", route)
		}
		if !authz.IsValidRouteClass(route.Class) {
			return fmt.Errorf("route inventory has invalid class %q for %s %s", route.Class, route.Method, route.Path)
		}
		key := route.Method + " " + route.Path
		if _, exists := seen[key]; exists {
			return fmt.Errorf("route inventory has duplicate route: %s", key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func classifyRoute(method string, path string) string {
	for _, route := range routeInventory {
		if route.Method == method && cpmroutes.PathMatches(route.Path, path) {
			return route.Class
		}
	}
	return authz.RouteClassDeprecatedDisabled
}

func authenticateBearerToken(r *http.Request, cfg authConfig, requestID string) (authz.Principal, authz.APIError, int, string) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(strings.ToLower(header), "bearer ") {
		return authz.Principal{}, authz.APIError{
			Code:    authCodeUnauthenticated,
			Message: errMsgAuthenticationRequired,
			Details: map[string]any{jsonKeyReason: "missing_or_malformed_authorization_header"},
		}, http.StatusUnauthorized, "missing_or_malformed_authorization_header"
	}
	rawToken := strings.TrimSpace(header[len("Bearer "):])
	if rawToken == "" {
		return authz.Principal{}, authz.APIError{
			Code:    authCodeUnauthenticated,
			Message: errMsgAuthenticationRequired,
			Details: map[string]any{jsonKeyReason: "empty_bearer_token"},
		}, http.StatusUnauthorized, "empty_bearer_token"
	}
	claims, err := parseAndValidateDiscoveryToken(rawToken, cfg.ClockSkewSec)
	if err != nil {
		return authz.Principal{}, authz.APIError{
			Code:    authCodeUnauthenticated,
			Message: errMsgAuthenticationRequired,
			Details: map[string]any{jsonKeyReason: "malformed_or_expired_session_token"},
		}, http.StatusUnauthorized, "malformed_or_expired_session_token"
	}
	validation, err := validateTokenWithDiscovery(r.Context(), rawToken, cfg, requestID)
	if err != nil {
		return authz.Principal{}, authz.APIError{
			Code:    authCodeValidationUnavailable,
			Message: "authentication validation unavailable",
			Details: map[string]any{jsonKeyReason: "session_validation_unavailable"},
		}, http.StatusServiceUnavailable, "session_validation_unavailable"
	}
	if !validation.Accepted {
		return authz.Principal{}, authz.APIError{
			Code:    authCodeUnauthenticated,
			Message: errMsgAuthenticationRequired,
			Details: map[string]any{jsonKeyReason: "session_validation_rejected"},
		}, http.StatusUnauthorized, "session_validation_rejected"
	}
	if validation.Claims != nil {
		claims = validation.Claims
	}
	userID, _ := claims["user_id"].(string)
	subject := userID
	tenantID, _ := claims["tenant_id"].(string)
	if strings.TrimSpace(userID) == "" {
		return authz.Principal{}, authz.APIError{
			Code:    authCodeUnauthenticated,
			Message: errMsgAuthenticationRequired,
			Details: map[string]any{jsonKeyReason: "missing_user_id_claim"},
		}, http.StatusUnauthorized, "missing_user_id_claim"
	}
	principal := authz.Principal{
		UserID:   userID,
		Subject:  subject,
		TenantID: tenantID,
		Claims:   claims,
	}
	if err := principal.Validate(); err != nil {
		return authz.Principal{}, authz.APIError{
			Code:    authCodeUnauthenticated,
			Message: errMsgAuthenticationRequired,
			Details: map[string]any{jsonKeyReason: "invalid_principal"},
		}, http.StatusUnauthorized, "invalid_principal"
	}
	return principal, authz.APIError{}, http.StatusOK, "session_validated"
}

func parseAndValidateDiscoveryToken(rawToken string, clockSkewSec int) (map[string]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(rawToken)
	if err != nil {
		return nil, fmt.Errorf("token decode: %w", err)
	}

	var envelope struct {
		Payload    string `json:"payload"`
		Signatures []struct {
			Protected string `json:"protected"`
			Signature string `json:"signature"`
		} `json:"signatures"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("token json: %w", err)
	}
	if envelope.Payload == "" || len(envelope.Signatures) < 2 {
		return nil, fmt.Errorf("missing payload or signatures")
	}

	algorithms := map[string]bool{jwtAlgEdDSA: false, jwtAlgMLDSA65: false}
	for _, signature := range envelope.Signatures {
		if signature.Protected == "" || signature.Signature == "" {
			return nil, fmt.Errorf("signature entry missing protected/signature")
		}
		protected, err := base64.RawURLEncoding.DecodeString(signature.Protected)
		if err != nil {
			return nil, fmt.Errorf("protected header decode: %w", err)
		}
		var header map[string]any
		if err := json.Unmarshal(protected, &header); err != nil {
			return nil, fmt.Errorf("protected header parse: %w", err)
		}
		if alg, _ := header["alg"].(string); alg != "" {
			if _, ok := algorithms[alg]; ok {
				algorithms[alg] = true
			}
		}
	}
	if !algorithms[jwtAlgEdDSA] || !algorithms[jwtAlgMLDSA65] {
		return nil, fmt.Errorf("missing required hybrid algorithms")
	}
	claimBytes, err := base64.RawURLEncoding.DecodeString(envelope.Payload)
	if err != nil {
		return nil, fmt.Errorf("decode claims: %w", err)
	}
	claims := map[string]any{}
	if err := json.Unmarshal(claimBytes, &claims); err != nil {
		return nil, fmt.Errorf("parse claims: %w", err)
	}
	if err := validateDiscoveryClaims(claims, clockSkewSec); err != nil {
		return nil, err
	}
	if _, ok := claims["email"].(string); !ok {
		return nil, fmt.Errorf("missing email claim")
	}
	return claims, nil
}

func validateDiscoveryClaims(claims map[string]any, clockSkewSec int) error {
	now := time.Now().Unix()
	leeway := int64(clockSkewSec)
	exp, err := claimAsUnix(claims["exp"])
	if err != nil {
		return fmt.Errorf("invalid exp: %w", err)
	}
	if now > exp+leeway {
		return fmt.Errorf("token expired")
	}
	return nil
}

func claimAsUnix(value any) (int64, error) {
	switch v := value.(type) {
	case float64:
		return int64(v), nil
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	default:
		return 0, fmt.Errorf("unsupported claim type %T", value)
	}
}

type discoveryValidationResponse struct {
	Accepted     bool           `json:"accepted"`
	ErrorMessage string         `json:"error,omitempty"`
	Claims       map[string]any `json:"claims,omitempty"`
}

type scanAuthorizationResponse struct {
	Allowed bool `json:"allowed"`
}

func validateTokenWithDiscovery(
	ctx context.Context,
	token string,
	cfg authConfig,
	requestID string,
) (discoveryValidationResponse, error) {
	timeout := time.Duration(cfg.SessionValidationTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	body, _ := json.Marshal(map[string]string{"token": token})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.SessionValidationURL, strings.NewReader(string(body)))
	if err != nil {
		return discoveryValidationResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	if cfg.SessionValidationServiceToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.SessionValidationServiceToken)
	}
	// TODO(auth-02): replace static service token header with first-class service identity mechanism (mTLS or signed service JWT).

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return discoveryValidationResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return discoveryValidationResponse{Accepted: false, ErrorMessage: fmt.Sprintf("discovery rejected token (%d)", resp.StatusCode)}, nil
	}
	if resp.StatusCode >= 500 {
		raw, _ := io.ReadAll(resp.Body)
		return discoveryValidationResponse{}, fmt.Errorf("session validation failed with status %d: %s", resp.StatusCode, string(raw))
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return discoveryValidationResponse{}, fmt.Errorf("unexpected session validation status %d: %s", resp.StatusCode, string(raw))
	}
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) == 0 {
		return discoveryValidationResponse{Accepted: true}, nil
	}
	var parsed discoveryValidationResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return discoveryValidationResponse{Accepted: true}, nil
	}
	// Backward compatibility: if endpoint replies with claims but no explicit accepted flag, treat 200 as accepted.
	if !parsed.Accepted && parsed.ErrorMessage == "" && parsed.Claims != nil {
		parsed.Accepted = true
	}
	if !parsed.Accepted && parsed.ErrorMessage == "" {
		parsed.Accepted = true
	}
	return parsed, nil
}

func respondAuthError(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func extractScanIDsForAuthorization(r *http.Request) ([]string, authz.APIError, int) {
	if r == nil {
		return nil, authz.APIError{}, http.StatusOK
	}
	// PR13g: scan authorization for this route uses 404 on deny; middleware would return 403.
	if r.Method == http.MethodPost && r.URL.Path == cpmroutes.PoliciesAssessmentRequest {
		return nil, authz.APIError{}, http.StatusOK
	}
	if r.Method == http.MethodGet && isOwnerPoliciesGETPath(r.URL.Path) {
		return scanIDsFromOwnerPoliciesGETQuery(r)
	}
	if r.Body == nil {
		return nil, authz.APIError{}, http.StatusOK
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
		return nil, authz.APIError{}, http.StatusOK
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, authz.APIError{
			Code:    authCodeScanPayloadReadFailed,
			Message: errMsgScanPayloadReadFailed,
		}, http.StatusBadRequest
	}
	r.Body = io.NopCloser(bytes.NewBuffer(body))
	if len(body) == 0 {
		return nil, authz.APIError{}, http.StatusOK
	}
	payload := map[string]any{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, authz.APIError{
			Code:    authCodeScanPayloadReadFailed,
			Message: errMsgScanPayloadReadFailed,
			Details: map[string]any{jsonKeyReason: authReasonScanPayloadNotJSONObject},
		}, http.StatusBadRequest
	}
	reason, err := scanIDKeyRefusal(body)
	if err != nil {
		// Cannot occur once the decode above succeeded: same refusal as rule 1.
		return nil, authz.APIError{
			Code:    authCodeScanPayloadReadFailed,
			Message: errMsgScanPayloadReadFailed,
			Details: map[string]any{jsonKeyReason: authReasonScanPayloadNotJSONObject},
		}, http.StatusBadRequest
	}
	if reason != "" {
		return nil, authz.APIError{
			Code:    authCodeScanIDMalformed,
			Message: errMsgScanIDMalformed,
			Details: map[string]any{jsonKeyReason: reason},
		}, http.StatusBadRequest
	}
	scanIDs, malformed := collectScanIDs(payload)
	if malformed {
		return nil, authz.APIError{
			Code:    authCodeScanIDMalformed,
			Message: errMsgScanIDMalformed,
			Details: map[string]any{jsonKeyReason: authReasonScanIDMalformed},
		}, http.StatusBadRequest
	}
	if len(scanIDs) == 0 {
		return nil, authz.APIError{}, http.StatusOK
	}
	base := scanIDs[0]
	for _, scanID := range scanIDs[1:] {
		if scanID != base {
			return nil, authz.APIError{
				Code:    authCodeScanIDConflict,
				Message: "scan_id values conflict",
				Details: map[string]any{jsonKeyReason: "scan_id_conflict"},
			}, http.StatusBadRequest
		}
	}
	return []string{base}, authz.APIError{}, http.StatusOK
}

func scanIDsFromOwnerPoliciesGETQuery(r *http.Request) ([]string, authz.APIError, int) {
	q := r.URL.Query()
	id := strings.TrimSpace(q.Get("id"))
	scanID := strings.TrimSpace(q.Get("scan_id"))
	if id != "" && scanID != "" {
		return nil, authz.APIError{
			Code:    authCodeScanIDConflict,
			Message: "id and scan_id are mutually exclusive",
			Details: map[string]any{jsonKeyReason: "mutually_exclusive_query_params"},
		}, http.StatusBadRequest
	}
	if scanID == "" {
		return nil, authz.APIError{}, http.StatusOK
	}
	norm, err := NormalizeDiscoveryScanID(scanID)
	if err != nil {
		return nil, authz.APIError{
			Code:    authCodeScanIDMalformed,
			Message: errMsgScanIDMalformed,
			Details: map[string]any{jsonKeyReason: authReasonScanIDMalformed},
		}, http.StatusBadRequest
	}
	return []string{norm}, authz.APIError{}, http.StatusOK
}

// isFoldedScanIDKey reports whether k differs from "scan_id" but matches it
// when letter case is ignored, as encoding/json does when it decodes a struct
// field (design 7.3 rule 5).
func isFoldedScanIDKey(k string) bool {
	return k != jsonFieldScanID && strings.EqualFold(k, jsonFieldScanID)
}

// objectKeyScan is what one pass over the keys of a JSON object finds.
type objectKeyScan struct {
	folded         bool
	scanIDRepeated bool
	policyContexts []json.RawMessage
}

// scanObjectKeys reads the keys of raw with json.Decoder.Token. A value that
// is not a JSON object has no keys and gives the zero scan.
func scanObjectKeys(raw []byte) (objectKeyScan, error) {
	var res objectKeyScan
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return res, fmt.Errorf("read object start: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return res, nil
	}
	scanIDs := 0
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return res, fmt.Errorf("read object key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return res, fmt.Errorf("object key is %T, not a string", keyTok)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return res, fmt.Errorf("read value of key %q: %w", key, err)
		}
		switch {
		case key == jsonFieldScanID:
			scanIDs++
		case isFoldedScanIDKey(key):
			res.folded = true
		case key == jsonFieldPolicyContext:
			res.policyContexts = append(res.policyContexts, value)
		}
	}
	res.scanIDRepeated = scanIDs > 1
	return res, nil
}

// scanIDKeyRefusal reads the keys of the top-level object of body and of every
// object value of a top-level policy_context key. It returns the reason of the
// refusal, in the fixed order folded key, repeated scan_id, repeated
// policy_context, or "" when the keys are accepted (design 7.3 rule 4).
func scanIDKeyRefusal(body []byte) (string, error) {
	top, err := scanObjectKeys(body)
	if err != nil {
		return "", err
	}
	folded, repeated := top.folded, top.scanIDRepeated
	for _, raw := range top.policyContexts {
		pc, err := scanObjectKeys(raw)
		if err != nil {
			return "", err
		}
		folded = folded || pc.folded
		repeated = repeated || pc.scanIDRepeated
	}
	switch {
	case folded:
		return authReasonScanIDKeyNotExact, nil
	case repeated:
		return authReasonScanIDKeyRepeated, nil
	case len(top.policyContexts) > 1:
		return authReasonPolicyContextKeyRepeated, nil
	}
	return "", nil
}

func collectScanIDs(payload map[string]any) ([]string, bool) {
	out := make([]string, 0, 2)
	add := func(raw any) bool {
		if raw == nil {
			return true
		}
		value, ok := raw.(string)
		if !ok {
			return false
		}
		value = strings.TrimSpace(value)
		if value == "" {
			// Explicit "" must match "no scan binding" (same as a missing key).
			return true
		}
		out = append(out, value)
		return true
	}
	// Canonical JSON field for scan binding: `scan_id` (top-level and under policy_context).
	if !add(payload["scan_id"]) {
		return nil, true
	}
	if pc, ok := payload[jsonFieldPolicyContext].(map[string]any); ok {
		if !add(pc["scan_id"]) {
			return nil, true
		}
	}
	return out, false
}

func authorizeScanAccess(
	ctx context.Context,
	principal authz.Principal,
	scanID string,
	cfg authConfig,
	requestID string,
) (authz.APIError, int, string) {
	if strings.TrimSpace(scanID) == "" {
		return authz.APIError{
			Code:    authCodeScanIDMalformed,
			Message: errMsgScanIDMalformed,
			Details: map[string]any{jsonKeyReason: authReasonScanIDMalformed},
		}, http.StatusBadRequest, authReasonScanIDMalformed
	}
	if strings.TrimSpace(cfg.ScanAuthorizationURL) == "" {
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthURLNotConfigured},
		}, http.StatusServiceUnavailable, authReasonScanAuthURLNotConfigured
	}
	timeoutSec := cfg.ScanAuthorizationTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 3
	}
	endpoint := strings.TrimSuffix(cfg.ScanAuthorizationURL, "/") + "/" + url.PathEscape(scanID) + "/can-read"
	// #nosec G704 -- URL is config ScanAuthorizationURL + path-escaped scanID
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthBuildFailed},
		}, http.StatusServiceUnavailable, authReasonScanAuthBuildFailed
	}
	req.Header.Set("X-User-Id", principal.UserID)
	if principal.TenantID != "" {
		req.Header.Set("X-Tenant-Id", principal.TenantID)
	}
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	if cfg.ScanAuthorizationServiceToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.ScanAuthorizationServiceToken)
	}
	client := &http.Client{Timeout: time.Duration(timeoutSec) * time.Second}
	// #nosec G704 -- same trusted ScanAuthorizationURL as request construction above
	resp, err := client.Do(req)
	if err != nil {
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthFailed},
		}, http.StatusServiceUnavailable, authReasonScanAuthFailed
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		var parsed scanAuthorizationResponse
		if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			return authz.APIError{
				Code:    authCodeScanUnavailable,
				Message: errMsgScanAuthorizationUnavailable,
				Details: map[string]any{jsonKeyReason: authReasonScanAuthInvalidResponse},
			}, http.StatusServiceUnavailable, authReasonScanAuthInvalidResponse
		}
		if !parsed.Allowed {
			return authz.APIError{
				Code:    authCodeScanForbidden,
				Message: "scan access denied",
				Details: map[string]any{jsonKeyReason: authReasonScanAuthDenied},
			}, http.StatusForbidden, authReasonScanAuthDenied
		}
		return authz.APIError{}, http.StatusOK, "scan_access_allowed"
	case http.StatusForbidden, http.StatusNotFound:
		return authz.APIError{
			Code:    authCodeScanForbidden,
			Message: "scan access denied",
			Details: map[string]any{jsonKeyReason: authReasonScanAuthDenied},
		}, http.StatusForbidden, authReasonScanAuthDenied
	case http.StatusUnauthorized:
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthUpstreamUnauthorized},
		}, http.StatusServiceUnavailable, authReasonScanAuthUpstreamUnauthorized
	default:
		if resp.StatusCode >= 500 {
			return authz.APIError{
				Code:    authCodeScanUnavailable,
				Message: errMsgScanAuthorizationUnavailable,
				Details: map[string]any{jsonKeyReason: authReasonScanAuthUpstream5xx},
			}, http.StatusServiceUnavailable, authReasonScanAuthUpstream5xx
		}
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthUnexpectedStatus},
		}, http.StatusServiceUnavailable, authReasonScanAuthUnexpectedStatus
	}
}

// authorizeScanReadForAssessment mirrors authorizeScanAccess but maps owner-scope deny to **404**
// for POST …/policies/assessment/request (WORKPLAN_API_PR PR13g).
func authorizeScanReadForAssessment(
	ctx context.Context,
	principal authz.Principal,
	scanID string,
	cfg authConfig,
	requestID string,
) (authz.APIError, int) {
	if strings.TrimSpace(scanID) == "" {
		return authz.APIError{
			Code:    authCodeScanIDMalformed,
			Message: errMsgScanIDMalformed,
			Details: map[string]any{jsonKeyReason: authReasonScanIDMalformed},
		}, http.StatusBadRequest
	}
	if strings.TrimSpace(cfg.ScanAuthorizationURL) == "" {
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthURLNotConfigured},
		}, http.StatusServiceUnavailable
	}
	timeoutSec := cfg.ScanAuthorizationTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 3
	}
	endpoint := strings.TrimSuffix(cfg.ScanAuthorizationURL, "/") + "/" + url.PathEscape(scanID) + "/can-read"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthBuildFailed},
		}, http.StatusServiceUnavailable
	}
	req.Header.Set("X-User-Id", principal.UserID)
	if principal.TenantID != "" {
		req.Header.Set("X-Tenant-Id", principal.TenantID)
	}
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	if cfg.ScanAuthorizationServiceToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.ScanAuthorizationServiceToken)
	}
	client := &http.Client{Timeout: time.Duration(timeoutSec) * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthFailed},
		}, http.StatusServiceUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		var parsed scanAuthorizationResponse
		if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			return authz.APIError{
				Code:    authCodeScanUnavailable,
				Message: errMsgScanAuthorizationUnavailable,
				Details: map[string]any{jsonKeyReason: authReasonScanAuthInvalidResponse},
			}, http.StatusServiceUnavailable
		}
		if !parsed.Allowed {
			return authz.APIError{
				Code:    authCodeScanForbidden,
				Message: errMsgScanNotFound,
				Details: map[string]any{jsonKeyReason: "scan_not_found"},
			}, http.StatusNotFound
		}
		return authz.APIError{}, http.StatusOK
	case http.StatusForbidden, http.StatusNotFound:
		return authz.APIError{
			Code:    authCodeScanForbidden,
			Message: errMsgScanNotFound,
			Details: map[string]any{jsonKeyReason: "scan_not_found"},
		}, http.StatusNotFound
	case http.StatusUnauthorized:
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthUpstreamUnauthorized},
		}, http.StatusServiceUnavailable
	default:
		if resp.StatusCode >= 500 {
			return authz.APIError{
				Code:    authCodeScanUnavailable,
				Message: errMsgScanAuthorizationUnavailable,
				Details: map[string]any{jsonKeyReason: authReasonScanAuthUpstream5xx},
			}, http.StatusServiceUnavailable
		}
		return authz.APIError{
			Code:    authCodeScanUnavailable,
			Message: errMsgScanAuthorizationUnavailable,
			Details: map[string]any{jsonKeyReason: authReasonScanAuthUnexpectedStatus},
		}, http.StatusServiceUnavailable
	}
}
