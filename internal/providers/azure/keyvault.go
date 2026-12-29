package azure

import (
	"context"
	"crypto/rsa"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"xprem/internal/crypto"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
)

// Key Vault refuses the storage account key the blob client uses: it only
// accepts an Entra identity.
var getKeyVaultCredential = sync.OnceValues(func() (azcore.TokenCredential, error) {
	return azidentity.NewDefaultAzureCredential(nil)
})

var keyVaultClientOptions *azkeys.ClientOptions

// Kept because a client asks its vault how to authenticate before its first
// call.
var keyVaultClients sync.Map // vault URL -> *azkeys.Client

func getKeyVaultClient(vaultURL string) (*azkeys.Client, error) {
	if client, known := keyVaultClients.Load(vaultURL); known {
		return client.(*azkeys.Client), nil
	}
	credential, err := getKeyVaultCredential()
	if err != nil {
		return nil, fmt.Errorf("error loading the Azure credentials: %w", err)
	}
	newClient, err := azkeys.NewClient(vaultURL, credential, keyVaultClientOptions)
	if err != nil {
		return nil, err
	}
	client, _ := keyVaultClients.LoadOrStore(vaultURL, newClient)
	return client.(*azkeys.Client), nil
}

// A key identifier is https://{vault}.vault.azure.net/keys/{name}/{version}.
func splitKeyIdentifier(keyIdentifier string) (vaultURL, name, version string) {
	vaultURL, nameAndVersion, _ := strings.Cut(keyIdentifier, "/keys/")
	name, version, _ = strings.Cut(nameAndVersion, "/")
	return vaultURL, name, version
}

func ReadKeyVaultPublicKey(ctx context.Context, keyIdentifier string) (*rsa.PublicKey, error) {
	vaultURL, name, version := splitKeyIdentifier(keyIdentifier)
	client, err := getKeyVaultClient(vaultURL)
	if err != nil {
		return nil, err
	}
	answer, err := client.GetKey(ctx, name, version, nil)
	if err != nil {
		return nil, err
	}
	if answer.Key == nil || answer.Key.Kty == nil {
		return nil, fmt.Errorf("key %s has no public key", keyIdentifier)
	}
	key := answer.Key
	if *key.Kty != azkeys.KeyTypeRSA && *key.Kty != azkeys.KeyTypeRSAHSM {
		return nil, &crypto.UnsuitableKeyError{Reason: "its type is " + string(*key.Kty)}
	}
	canSign := slices.ContainsFunc(key.KeyOps, func(operation *azkeys.KeyOperation) bool {
		return operation != nil && *operation == azkeys.KeyOperationSign
	})
	if !canSign {
		return nil, &crypto.UnsuitableKeyError{Reason: "its permitted operations do not include sign"}
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(key.N), E: int(new(big.Int).SetBytes(key.E).Int64())}, nil
}

func SignWithKeyVault(ctx context.Context, keyIdentifier string, sha256Digest []byte) ([]byte, error) {
	vaultURL, name, version := splitKeyIdentifier(keyIdentifier)
	client, err := getKeyVaultClient(vaultURL)
	if err != nil {
		return nil, err
	}
	answer, err := client.Sign(ctx, name, version, azkeys.SignParameters{
		Algorithm: to.Ptr(azkeys.SignatureAlgorithmRS256),
		Value:     sha256Digest,
	}, nil)
	if err != nil {
		return nil, err
	}
	return answer.Result, nil
}
