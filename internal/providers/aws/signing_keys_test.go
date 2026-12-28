package aws_test

import (
	"testing"
	"xprem/config"
	"xprem/internal/providers/aws"
	"xprem/internal/services"
	"xprem/internal/services/signingkeytest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSigningKeysInSecretsManager(t *testing.T) {
	prefix := uuid.NewString() + "/"
	signingkeytest.Run(t, config.KeysModeAWSSM, func(secret string) string { return prefix + secret }, signingkeytest.UseAWSSecrets(t))
}

// Adding a key can name the secret an app already signs with. Were its value
// forgotten here, the next FetchSecret would exit the process.
func TestRefusedFreshReadKeepsTheValueInUse(t *testing.T) {
	set := signingkeytest.UseAWSSecrets(t)
	name := uuid.NewString()
	set(name, "main key")
	require.Equal(t, "main key", aws.FetchSecret(name))
	set(name, "")
	_, err := aws.FetchFreshSecret(name)
	require.Error(t, err)
	require.Equal(t, "main key", aws.FetchSecret(name))
}

func TestRetiringADatabaseKeyDoesNotExitWithoutTheMasterKey(t *testing.T) {
	signingkeytest.UseAWSSecrets(t)
	t.Setenv("AWSSM_DB_KEYS_MASTER_KEY_SECRET_ID", uuid.NewString())
	app := config.AppConfig{
		Keys:                  config.KeysConfig{Mode: config.KeysModeDatabase, SealedPrivateKey: "sealed"},
		AdditionalSigningKeys: config.SigningKeys{"next": {SealedPrivateKey: "sealed"}},
	}
	err := services.NewAppService(nil).RetireSigningKey(t.Context(), app, config.MainSigningKeyID)
	require.ErrorIs(t, err, services.ErrNoOtherWorkingSigningKey)
}
