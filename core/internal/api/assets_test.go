package api

import (
	"maps"
	"testing"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
)

// AddAsset and SetAssetStatus cast Core's enums to the Ledger's.
func TestAssetEnums(t *testing.T) {
	for name, same := range map[string]bool{
		"AssetClass":  maps.Equal(corev1.AssetClass_name, ledgerv1.AssetClass_name),
		"Rounding":    maps.Equal(corev1.Rounding_name, ledgerv1.Rounding_name),
		"AssetStatus": maps.Equal(corev1.AssetStatus_name, ledgerv1.AssetStatus_name),
	} {
		if !same {
			t.Errorf("%s: Core's values differ from the Ledger's", name)
		}
	}
}
