package api

import (
	"errors"
	"testing"
)

func TestObservationPayloadFromDiscoveryWalletScanDetail_tlsRejected(t *testing.T) {
	detail := []byte(`{"scan_family":"tls","scan_id":"705c9700-0000-4000-8000-000000000002","status":"completed","result":{"target_address":"0x1"}}`)
	_, err := ObservationPayloadFromDiscoveryWalletScanDetail(detail)
	if !errors.Is(err, ErrWalletScanDetailTLS) {
		t.Fatalf("expected ErrWalletScanDetailTLS, got %v", err)
	}
}

func TestObservationPayloadFromDiscoveryWalletScanDetail_noResult(t *testing.T) {
	detail := []byte(`{"scan_id":"705c9700-0000-4000-8000-000000000003","status":"requested"}`)
	_, err := ObservationPayloadFromDiscoveryWalletScanDetail(detail)
	if !errors.Is(err, ErrWalletScanDetailNoResult) {
		t.Fatalf("expected ErrWalletScanDetailNoResult, got %v", err)
	}
}

// CA1.4: only account_type "eoa" is eligible (§7.1 rule 2).
func TestEnsureWalletScanDetailEOA(t *testing.T) {
	cases := []struct {
		name, detail string
		wantNil      bool
		wantNotEOA   bool
	}{
		{"eoa", `{"result":{"account_type":"eoa"}}`, true, false},
		{"contract", `{"result":{"account_type":"contract"}}`, false, true},
		{"blank", `{"result":{"account_type":"blank"}}`, false, true},
		{"empty", `{"result":{"account_type":""}}`, false, true},
		{"absent", `{"result":{"target_address":"0x1"}}`, false, true},
		{"null account_type", `{"result":{"account_type":null}}`, false, true},
		{"uppercase is not normalized", `{"result":{"account_type":"EOA"}}`, false, true},
		{"smart_account", `{"result":{"account_type":"smart_account"}}`, false, true},
		{"null result", `{"result":null}`, false, true},
		{"missing result", `{"status":"failed"}`, false, true},
		{"not json", `not json`, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := EnsureWalletScanDetailEOA([]byte(tc.detail))
			switch {
			case tc.wantNil && err != nil:
				t.Fatalf("want nil, got %v", err)
			case tc.wantNotEOA && !errors.Is(err, ErrWalletScanDetailNotEOA):
				t.Fatalf("want ErrWalletScanDetailNotEOA, got %v", err)
			case !tc.wantNil && !tc.wantNotEOA && (err == nil || errors.Is(err, ErrWalletScanDetailNotEOA)):
				t.Fatalf("want a decode error, got %v", err)
			}
		})
	}
}

// CA1.4: the assessment payload builder refuses a non-eoa scan; a TLS scan stays a TLS refusal (§7.1 rule 4).
func TestObservationPayloadFromDiscoveryWalletScanDetail_NotEOA(t *testing.T) {
	contract := []byte(`{"scan_id":"s","status":"completed","result":{"target_address":"0x742d35cc6634c0532925a3b844bc454e4438f44e","chain_ids":[1],"account_type":"contract","current_pq_posture":"hybrid"}}`)
	if _, err := ObservationPayloadFromDiscoveryWalletScanDetail(contract); !errors.Is(err, ErrWalletScanDetailNotEOA) {
		t.Fatalf("contract: want ErrWalletScanDetailNotEOA, got %v", err)
	}
	tls := []byte(`{"scan_family":"tls","scan_id":"s","status":"completed","result":{"target_address":"https://example.com"}}`)
	if _, err := ObservationPayloadFromDiscoveryWalletScanDetail(tls); !errors.Is(err, ErrWalletScanDetailTLS) {
		t.Fatalf("tls: want ErrWalletScanDetailTLS, got %v", err)
	}
}
