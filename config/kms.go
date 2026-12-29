package config

import (
	"fmt"
	"regexp"
)

type KMSService string

const (
	KMSServiceAWS    KMSService = "aws"
	KMSServiceGoogle KMSService = "google"
	KMSServiceAzure  KMSService = "azure"
)

// Each form names one key that never changes: an AWS alias, or an Azure key
// without its version, could move to another key while builds embed the
// certificate of the first one. The Azure host is fixed because the server
// sends it an access token.
var kmsKeyAddresses = map[KMSService]*regexp.Regexp{
	KMSServiceAWS:    regexp.MustCompile(`^arn:aws[a-z-]*:kms:[a-z0-9-]+:[0-9]{12}:key/[A-Za-z0-9-]+$`),
	KMSServiceGoogle: regexp.MustCompile(`^projects/[a-z0-9-]+/locations/[a-z0-9-]+/keyRings/[A-Za-z0-9_-]+/cryptoKeys/[A-Za-z0-9_-]+/cryptoKeyVersions/[0-9]+$`),
	KMSServiceAzure:  regexp.MustCompile(`^https://[a-z0-9-]+\.vault\.azure\.net/keys/[A-Za-z0-9-]+/[0-9a-f]{32}$`),
}

// KMSServiceOf returns the service that holds the key, or "" when the address
// has none of the accepted forms.
func KMSServiceOf(kmsKeyAddress string) KMSService {
	for service, form := range kmsKeyAddresses {
		if form.MatchString(kmsKeyAddress) {
			return service
		}
	}
	return ""
}

// ValidateKMSKeyAddress does not echo a refused address: it may be a key
// pasted in place of its address.
func ValidateKMSKeyAddress(kmsKeyAddress, fieldPath string) error {
	if KMSServiceOf(kmsKeyAddress) == "" {
		return fmt.Errorf("%s must be the address of one key: "+
			"arn:aws:kms:{region}:{account}:key/{id} (not an alias), "+
			"projects/{project}/locations/{location}/keyRings/{ring}/cryptoKeys/{key}/cryptoKeyVersions/{number}, or "+
			"https://{vault}.vault.azure.net/keys/{name}/{version}", fieldPath)
	}
	return nil
}
