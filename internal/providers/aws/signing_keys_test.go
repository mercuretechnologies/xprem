package aws_test

import (
	"testing"
	"xprem/config"
	"xprem/internal/services/signingkeytest"

	"github.com/google/uuid"
)

func TestSigningKeysInSecretsManager(t *testing.T) {
	prefix := uuid.NewString() + "/"
	signingkeytest.Run(t, config.KeysModeAWSSM, func(secret string) string { return prefix + secret }, signingkeytest.UseAWSSecrets(t))
}
