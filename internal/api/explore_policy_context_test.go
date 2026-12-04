package api

import "testing"

// CA1.4: only eoa maps to eoa, every other value maps to unknown (§7.1 rule 5).
func TestNormalizeWireAccountKind(t *testing.T) {
	cases := map[string]string{
		"eoa": "eoa", "EOA": "eoa", " eoa ": "eoa",
		"contract": "unknown", "blank": "unknown", "smart_account": "unknown",
		"AA": "unknown", "erc4337_smart_account": "unknown", "": "unknown",
	}
	for in, want := range cases {
		if got := normalizeWireAccountKind(in); got != want {
			t.Errorf("normalizeWireAccountKind(%q) = %q, want %q", in, got, want)
		}
	}
}

// CA1.4: the Discovery envelope's result is read through account_type; a wallet_type key is ignored (§7.1 rule 5).
func TestParsePolicyContextFlexible_EnvelopeReadsAccountType(t *testing.T) {
	raw := []byte(`{"scan_id":"s","status":"completed","result":{"target_address":"0x1","chain_ids":[1],"account_type":"eoa","wallet_type":"smart_account"}}`)
	pc, err := parsePolicyContextFlexible(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if pc.WalletType != "eoa" {
		t.Fatalf("WalletType = %q, want eoa", pc.WalletType)
	}
}
