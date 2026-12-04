package app

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/api"
)

const (
	walletAuthCodeScanNotLatest        = "SCAN_NOT_LATEST"
	walletAuthCodeDiscoveryUnavailable = "DISCOVERY_UNAVAILABLE"
)

// w2GateError is returned when W2 (latest completed owner-scoped scan) fails.
// Shared by explore, wallet-challenges, and signed POST /policies (RD-P6).
type w2GateError struct {
	code    string
	message string
	status  int
}

// ensureOwnerScopedW2 requires scanID to be the latest completed Discovery wallet
// scan for walletAddress (owner-scoped via the caller's JWT). Fail-closed when
// Discovery is unset, times out, or returns 5xx (ADR §3.2 norme 8 / RD-P5–P6).
func ensureOwnerScopedW2(ctx context.Context, r *http.Request, cfg authConfig, requestID, walletAddress, scanID string) *w2GateError {
	if strings.TrimSpace(cfg.DiscoveryHTTPBaseURL) == "" {
		return &w2GateError{
			code:    walletAuthCodeDiscoveryUnavailable,
			message: "discovery is unavailable",
			status:  http.StatusServiceUnavailable,
		}
	}
	authz := ""
	if r != nil {
		authz = r.Header.Get("Authorization")
	}
	latest, err := fetchWalletLatestCompletedScanID(ctx, cfg, authz, requestID, walletAddress)
	if err != nil {
		return &w2GateError{
			code:    walletAuthCodeDiscoveryUnavailable,
			message: "discovery is unavailable",
			status:  http.StatusServiceUnavailable,
		}
	}
	if strings.TrimSpace(latest) == "" {
		return &w2GateError{
			code:    walletAuthCodeScanNotLatest,
			message: "scan_id is not the latest completed wallet scan for this address",
			status:  http.StatusUnprocessableEntity,
		}
	}
	normLatest, normErr := NormalizeDiscoveryScanID(latest)
	if normErr != nil {
		return &w2GateError{
			code:    walletAuthCodeDiscoveryUnavailable,
			message: "discovery is unavailable",
			status:  http.StatusServiceUnavailable,
		}
	}
	if !strings.EqualFold(normLatest, strings.TrimSpace(scanID)) {
		return &w2GateError{
			code:    walletAuthCodeScanNotLatest,
			message: "scan_id is not the latest completed wallet scan for this address",
			status:  http.StatusUnprocessableEntity,
		}
	}
	return nil
}

// ensureScanAddressEOA requires the Discovery detail of scanID to qualify the
// address as an eoa (design §7.2, OC-P29b). Like ensureOwnerScopedW2 it is
// fail-closed: a transport error, a status other than 200, or an unreadable
// detail gives DISCOVERY_UNAVAILABLE.
func ensureScanAddressEOA(ctx context.Context, r *http.Request, cfg authConfig, requestID, scanID string) *w2GateError {
	authz := ""
	if r != nil {
		authz = r.Header.Get("Authorization")
	}
	detail, status, err := fetchDiscoveryWalletScanDetail(ctx, cfg, authz, requestID, scanID)
	if err != nil || status != http.StatusOK {
		return discoveryUnavailableGateError()
	}
	if eoaErr := api.EnsureWalletScanDetailEOA(detail); eoaErr != nil {
		if errors.Is(eoaErr, api.ErrWalletScanDetailNotEOA) {
			return &w2GateError{
				code:    errCodeAddressNotEOA,
				message: errMsgAddressNotEOA,
				status:  http.StatusUnprocessableEntity,
			}
		}
		return discoveryUnavailableGateError()
	}
	return nil
}

func discoveryUnavailableGateError() *w2GateError {
	return &w2GateError{
		code:    walletAuthCodeDiscoveryUnavailable,
		message: "discovery is unavailable",
		status:  http.StatusServiceUnavailable,
	}
}
