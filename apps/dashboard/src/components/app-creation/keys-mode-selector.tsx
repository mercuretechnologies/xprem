import { KeysMode } from '@/lib/api';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { SelectableCard } from './selectable-card';
import { AppCreation } from './use-app-creation';

type KeysModeSelectorProps = {
  creation: AppCreation;
  disabled: boolean;
};

const KEYS_MODES: { id: KeysMode; label: string; desc: string }[] = [
  {
    id: 'database',
    label: 'Managed for you',
    desc: 'Keys are generated, sealed with the master key and stored in the database.',
  },
  {
    id: 'aws-secrets-manager',
    label: 'AWS Secrets Manager',
    desc: 'Keys are fetched from secrets you manage in AWS.',
  },
  {
    id: 'gcp-secret-manager',
    label: 'Google Secret Manager',
    desc: 'Keys are fetched from secret versions you manage in Google Cloud.',
  },
  {
    id: 'key-management-service',
    label: 'Key management service',
    desc: 'AWS KMS, Google Cloud KMS or Azure Key Vault signs. The private key never leaves it.',
  },
];

// Same format the server checks when it creates the app.
const GCP_SECRET_VERSION_PATTERN = String.raw`\s*projects/[a-z0-9\-]+/secrets/[A-Za-z0-9_\-]+/versions/([0-9]+|latest)\s*`;
// A numbered version on purpose: "latest" is accepted too, but it moves when a
// version is added, and an app's signing key must not change without notice.
const GCP_SECRET_VERSION_PLACEHOLDER = 'projects/my-project/secrets/my-secret/versions/1';

type SecretFieldProps = {
  id: string;
  label: string;
  placeholder: string;
  value: string;
  onChange: (v: string) => void;
  disabled: boolean;
  pattern?: string;
  title?: string;
};

export const SecretField = ({ id, label, onChange, ...input }: SecretFieldProps) => (
  <div className="space-y-1.5">
    <Label htmlFor={id} className="text-xs font-medium text-foreground">
      {label}
    </Label>
    <Input
      id={id}
      onChange={e => onChange(e.target.value)}
      className="h-9 bg-background"
      required
      {...input}
    />
  </div>
);

export const SecretFields = ({ children }: { children: React.ReactNode }) => (
  <div className="space-y-3 p-3 rounded-lg border border-dashed border-border bg-muted/20 animate-in fade-in-50 duration-200">
    {children}
  </div>
);

type KmsKeyFieldProps = Pick<SecretFieldProps, 'value' | 'onChange' | 'disabled'>;

export const KmsKeyField = (props: KmsKeyFieldProps) => (
  <SecretFields>
    <p className="text-xs leading-relaxed text-muted-foreground">
      Create an RSA 2048 key that signs with PKCS#1 v1.5 and SHA-256, and allow this server to read
      its public key and to sign with it. One signature is requested to check the key.
    </p>
    <SecretField
      id="kmsKeyAddress"
      label="Key address"
      placeholder="arn:aws:kms:eu-west-1:123456789012:key/..."
      {...props}
    />
    <ul className="space-y-1 break-all text-xs text-muted-foreground">
      <li>
        AWS, the key ARN: <code>arn:aws:kms:…:key/…</code>
      </li>
      <li>
        Google Cloud, the key version: <code>projects/…/cryptoKeyVersions/1</code>
      </li>
      <li>
        Azure, the key identifier with its version:{' '}
        <code>https://my-vault.vault.azure.net/keys/my-key/…</code>
      </li>
    </ul>
  </SecretFields>
);

export const KeysModeSelector = ({ creation, disabled }: KeysModeSelectorProps) => (
  <>
    <div className="space-y-2">
      <Label>Signing keys</Label>
      <div className="grid grid-cols-1 gap-2">
        {KEYS_MODES.map(mode => (
          <SelectableCard
            key={mode.id}
            control="radio"
            name="keysMode"
            value={mode.id}
            selected={creation.keysMode === mode.id}
            onSelect={() => creation.setKeysMode(mode.id)}
            disabled={disabled}>
            <span className="text-sm font-medium text-foreground">{mode.label}</span>
            <span className="text-xs text-muted-foreground">{mode.desc}</span>
          </SelectableCard>
        ))}
      </div>
    </div>

    {creation.keysMode === 'aws-secrets-manager' && (
      <SecretFields>
        <SecretField
          id="publicSecretId"
          label="AWS Secret ID (Public Key)"
          placeholder="arn:aws:secretsmanager:..."
          value={creation.publicSecretId}
          onChange={creation.setPublicSecretId}
          disabled={disabled}
        />
        <SecretField
          id="privateSecretId"
          label="AWS Secret ID (Private Key)"
          placeholder="arn:aws:secretsmanager:..."
          value={creation.privateSecretId}
          onChange={creation.setPrivateSecretId}
          disabled={disabled}
        />
      </SecretFields>
    )}

    {creation.keysMode === 'gcp-secret-manager' && (
      <SecretFields>
        <SecretField
          id="publicSecretVersionName"
          label="Secret version name (Public Key)"
          placeholder={GCP_SECRET_VERSION_PLACEHOLDER}
          value={creation.publicSecretVersionName}
          onChange={creation.setPublicSecretVersionName}
          disabled={disabled}
          pattern={GCP_SECRET_VERSION_PATTERN}
          title={GCP_SECRET_VERSION_PLACEHOLDER}
        />
        <SecretField
          id="privateSecretVersionName"
          label="Secret version name (Private Key)"
          placeholder={GCP_SECRET_VERSION_PLACEHOLDER}
          value={creation.privateSecretVersionName}
          onChange={creation.setPrivateSecretVersionName}
          disabled={disabled}
          pattern={GCP_SECRET_VERSION_PATTERN}
          title={GCP_SECRET_VERSION_PLACEHOLDER}
        />
      </SecretFields>
    )}

    {creation.keysMode === 'key-management-service' && (
      <KmsKeyField
        value={creation.kmsKeyAddress}
        onChange={creation.setKmsKeyAddress}
        disabled={disabled}
      />
    )}
  </>
);
