package services

import "testing"

func PatchProtocolFixture(t *testing.T) (*ExpoProtocolService, AssetResolutionParams, []byte) {
	t.Helper()
	h, service, _ := patchHarness(t)
	return service, patchParams(h), patchTestPatch
}
