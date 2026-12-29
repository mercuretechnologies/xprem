package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestKMSServiceOfAcceptsOnlyTheAddressOfOneKey(t *testing.T) {
	const googleKey = "projects/p/locations/global/keyRings/r/cryptoKeys/k"
	const azureVersion = "0123456789abcdef0123456789abcdef"
	for address, service := range map[string]KMSService{
		"arn:aws:kms:eu-west-1:123456789012:key/mrk-1234abcd":                   KMSServiceAWS,
		googleKey + "/cryptoKeyVersions/1":                                      KMSServiceGoogle,
		"https://my-vault.vault.azure.net/keys/my-key/" + azureVersion:          KMSServiceAzure,
		"arn:aws:kms:eu-west-1:123456789012:alias/my-key":                       "",
		"1234abcd-12ab-34cd-56ef-1234567890ab":                                  "",
		googleKey:                                                               "",
		googleKey + "/cryptoKeyVersions/1/../2?alt=json":                        "",
		"https://my-vault.vault.azure.net/keys/my-key":                          "",
		"http://my-vault.vault.azure.net/keys/my-key/" + azureVersion:           "",
		"https://vault.azure.net.evil.com/keys/my-key/" + azureVersion:          "",
		"https://evil.com/.vault.azure.net/keys/my-key/" + azureVersion:         "",
		"https://my-vault.vault.azure.net@evil.com/keys/my-key/" + azureVersion: "",
	} {
		assert.Equal(t, service, KMSServiceOf(address), address)
	}
}
