package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	v01 "github.com/create2-labs/cafe-contracts/observation/wallet/v01"
	"github.com/create2-labs/cafe-crypto-policy-mgt/internal/domain/walletobserved"
)

var (
	// ErrWalletScanDetailTLS indicates a non-wallet scan family (TLS) — CPM assessment is wallet-only (PR13g).
	ErrWalletScanDetailTLS = errors.New("wallet scan detail is not a wallet scan")
	// ErrWalletScanDetailNoResult indicates missing `result` on the Discovery v1 wallet scan detail payload.
	ErrWalletScanDetailNoResult = errors.New("wallet scan detail has no result yet")
	// ErrWalletScanDetailNotEOA indicates a scan whose Discovery detail does not qualify the address as an eoa.
	ErrWalletScanDetailNotEOA = errors.New("wallet scan address is not an eoa")
)

// EnsureWalletScanDetailEOA returns nil only when the Discovery scan detail has
// result.account_type "eoa"; any other value or an absent result gives
// ErrWalletScanDetailNotEOA (design §7.1 rule 2, plan N2).
func EnsureWalletScanDetailEOA(detail []byte) error {
	var probe struct {
		Result *struct {
			AccountType string `json:"account_type"`
		} `json:"result"`
	}
	if err := json.Unmarshal(detail, &probe); err != nil {
		return fmt.Errorf("wallet scan detail: %w", err)
	}
	if probe.Result == nil || probe.Result.AccountType != string(v01.AccountKindEOA) {
		return ErrWalletScanDetailNotEOA
	}
	return nil
}

// ObservationPayloadFromDiscoveryWalletScanDetail maps Discovery GET /discovery/v1/wallets/scans/{scan_id}
// JSON into the wallet-observed v0.1 payload used inside policy.assessment.requested (PR13g).
func ObservationPayloadFromDiscoveryWalletScanDetail(detail []byte) (walletobserved.Payload, error) {
	var probe struct {
		ScanFamily string          `json:"scan_family"`
		Result     json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(detail, &probe); err != nil {
		return walletobserved.Payload{}, fmt.Errorf("wallet scan detail: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(probe.ScanFamily), "tls") {
		return walletobserved.Payload{}, ErrWalletScanDetailTLS
	}
	if len(bytesTrimSpaceJSON(probe.Result)) == 0 || string(probe.Result) == "null" {
		return walletobserved.Payload{}, ErrWalletScanDetailNoResult
	}
	if err := EnsureWalletScanDetailEOA(detail); err != nil {
		return walletobserved.Payload{}, err
	}
	pc, err := parsePolicyContextFlexible(detail)
	if err != nil {
		return walletobserved.Payload{}, err
	}
	return observationFromWalletPolicyContext(pc)
}
