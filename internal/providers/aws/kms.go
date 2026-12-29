package aws

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"xprem/internal/crypto"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

var kmsClient atomic.Pointer[kms.Client]

func getKMSClient() (*kms.Client, error) {
	if client := kmsClient.Load(); client != nil {
		return client, nil
	}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		return nil, fmt.Errorf("error loading AWS configuration: %w", err)
	}
	kmsClient.CompareAndSwap(nil, kms.NewFromConfig(cfg))
	return kmsClient.Load(), nil
}

// The key can be in another region than the rest of the server.
func inRegionOfKey(keyARN string) func(*kms.Options) {
	return func(options *kms.Options) { options.Region = strings.Split(keyARN, ":")[3] }
}

func ReadKMSPublicKey(ctx context.Context, keyARN string) (*rsa.PublicKey, error) {
	client, err := getKMSClient()
	if err != nil {
		return nil, err
	}
	answer, err := client.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: &keyARN}, inRegionOfKey(keyARN))
	if err != nil {
		return nil, err
	}
	if !slices.Contains(answer.SigningAlgorithms, types.SigningAlgorithmSpecRsassaPkcs1V15Sha256) {
		return nil, &crypto.UnsuitableKeyError{Reason: fmt.Sprintf("its spec is %s and its usage is %s", answer.KeySpec, answer.KeyUsage)}
	}
	publicKey, err := x509.ParsePKIXPublicKey(answer.PublicKey)
	if err != nil {
		return nil, err
	}
	rsaPublicKey, isRSA := publicKey.(*rsa.PublicKey)
	if !isRSA {
		return nil, &crypto.UnsuitableKeyError{Reason: "it is not an RSA key"}
	}
	return rsaPublicKey, nil
}

func SignWithKMS(ctx context.Context, keyARN string, sha256Digest []byte) ([]byte, error) {
	client, err := getKMSClient()
	if err != nil {
		return nil, err
	}
	answer, err := client.Sign(ctx, &kms.SignInput{
		KeyId:            &keyARN,
		Message:          sha256Digest,
		MessageType:      types.MessageTypeDigest,
		SigningAlgorithm: types.SigningAlgorithmSpecRsassaPkcs1V15Sha256,
	}, inRegionOfKey(keyARN))
	if err != nil {
		return nil, err
	}
	return answer.Signature, nil
}
