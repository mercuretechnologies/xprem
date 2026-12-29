import { FormEvent, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Button } from '@/components/ui/button';
import { DeleteDialog } from '@/components/ui/delete-dialog';
import {
  KmsKeyField,
  SecretField,
  SecretFields,
} from '@/components/app-creation/keys-mode-selector';
import { useAppPermission, usePermissions } from '@/ee/lib/PermissionsContext';
import { useToast } from '@/hooks/use-toast';
import { api, describeApiError, KeysConfig, KeysMode, NewSigningKey } from '@/lib/api';

const SECRET_FIELDS = {
  'aws-secrets-manager': {
    manager: 'AWS',
    label: 'AWS Secret ID',
    placeholder: 'arn:aws:secretsmanager:...',
  },
  'gcp-secret-manager': {
    manager: 'Google Cloud',
    label: 'Secret version name',
    placeholder: 'projects/my-project/secrets/my-secret/versions/1',
  },
};

export function SigningKeys({
  appId,
  mode,
  additionalKeys,
}: {
  appId: string;
  mode: KeysMode;
  additionalKeys?: Record<string, { keys: KeysConfig }>;
}) {
  const canRead = useAppPermission('certificate:read', 'admin-only');
  const { isAdmin } = usePermissions();
  const { toast } = useToast();
  const queryClient = useQueryClient();
  const queryKey = ['signingKeys', appId];
  const keys = useQuery({ queryKey, queryFn: () => api.listSigningKeys(appId) });
  const [retiring, setRetiring] = useState<string>();
  const secretFields =
    mode === 'database' ? undefined : SECRET_FIELDS[mode as keyof typeof SECRET_FIELDS];
  const isKms = mode === 'key-management-service';
  const [adding, setAdding] = useState(false);
  const [publicSecret, setPublicSecret] = useState('');
  const [privateSecret, setPrivateSecret] = useState('');
  const [kmsKeyAddress, setKmsKeyAddress] = useState('');
  const reportError = (error: unknown) =>
    toast({ ...describeApiError(error, 'Signing key request failed'), variant: 'destructive' });

  const add = useMutation({
    mutationFn: (newKey?: NewSigningKey) => api.addSigningKey(appId, newKey),
    onSuccess: ({ keyId }) => {
      toast({
        title: mode === 'database' ? 'Signing key generated' : 'Signing key added',
        description: keyId,
      });
      setAdding(false);
      setPublicSecret('');
      setPrivateSecret('');
      setKmsKeyAddress('');
      return Promise.all([
        queryClient.invalidateQueries({ queryKey }),
        queryClient.invalidateQueries({ queryKey: ['appDetails', appId] }),
      ]);
    },
    onError: reportError,
  });
  const retire = useMutation({
    mutationFn: (id: string) => api.retireSigningKey(appId, id),
    onSuccess: () => {
      setRetiring(undefined);
      toast({ title: 'Signing key retired' });
    },
    onError: reportError,
    onSettled: () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey }),
        queryClient.invalidateQueries({ queryKey: ['appDetails', appId] }),
      ]),
  });
  const download = async (id: string) => {
    try {
      const pem = await api.downloadAppCertificate(appId, id);
      const url = URL.createObjectURL(new Blob([pem], { type: 'application/x-pem-file' }));
      const link = document.createElement('a');
      link.href = url;
      link.download = `certificate-${id}.pem`;
      link.click();
      URL.revokeObjectURL(url);
    } catch (error) {
      reportError(error);
    }
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    add.mutate(
      isKms
        ? { kmsKeyAddress: kmsKeyAddress.trim() }
        : { publicSecret: publicSecret.trim(), privateSecret: privateSecret.trim() }
    );
  };

  return (
    <div className="space-y-3">
      <p className="text-xs leading-relaxed text-muted-foreground">
        Embed the certificate in your build and set <code>updates.codeSigningMetadata.keyid</code>{' '}
        to its key ID. Keep each key active while its builds receive updates.
      </p>
      {keys.isPending && <p className="text-sm text-muted-foreground">Loading signing keys…</p>}
      {keys.isError && (
        <p role="alert" className="text-sm text-destructive">
          {keys.error.message}
        </p>
      )}
      <ul className="divide-y">
        {keys.data?.map(id => (
          <li key={id} className="flex flex-wrap items-center justify-between gap-2 py-2">
            <div className="min-w-0 space-y-1">
              <code className="select-all break-all text-xs">{id}</code>
              {additionalKeys?.[id] && (
                <p className="break-all font-mono text-xs text-muted-foreground">
                  {additionalKeys[id].keys.kmsKeyAddress ??
                    additionalKeys[id].keys.publicSecretId ??
                    additionalKeys[id].keys.publicSecretVersionName}
                  <br />
                  {additionalKeys[id].keys.privateSecretId ??
                    additionalKeys[id].keys.privateSecretVersionName}
                </p>
              )}
            </div>
            <div className="flex gap-2">
              {canRead && (
                <Button variant="outline" size="sm" onClick={() => download(id)}>
                  Download certificate
                </Button>
              )}
              {isAdmin && keys.data.length > 1 && (
                <Button variant="ghost" size="sm" onClick={() => setRetiring(id)}>
                  Retire
                </Button>
              )}
            </div>
          </li>
        ))}
      </ul>
      {isAdmin && mode === 'database' && (
        <Button size="sm" onClick={() => add.mutate(undefined)} disabled={add.isPending}>
          {add.isPending ? 'Generating…' : 'Generate signing key'}
        </Button>
      )}
      {isAdmin && (secretFields || isKms) && !adding && (
        <Button size="sm" onClick={() => setAdding(true)}>
          Add key
        </Button>
      )}
      {isAdmin && (secretFields || isKms) && adding && (
        <form onSubmit={submit} className="space-y-3">
          {isKms && (
            <KmsKeyField
              value={kmsKeyAddress}
              onChange={setKmsKeyAddress}
              disabled={add.isPending}
            />
          )}
          {secretFields && (
            <SecretFields>
              <p className="text-xs leading-relaxed text-muted-foreground">
                The key is fetched from two secrets you manage in {secretFields.manager}: an RSA key
                pair in PEM format. Create them first, nothing is created or changed there.
              </p>
              <SecretField
                id="publicSecret"
                label={`${secretFields.label} (Public Key)`}
                placeholder={secretFields.placeholder}
                value={publicSecret}
                onChange={setPublicSecret}
                disabled={add.isPending}
              />
              <SecretField
                id="privateSecret"
                label={`${secretFields.label} (Private Key)`}
                placeholder={secretFields.placeholder}
                value={privateSecret}
                onChange={setPrivateSecret}
                disabled={add.isPending}
              />
            </SecretFields>
          )}
          <div className="flex flex-wrap gap-2">
            <Button type="submit" size="sm" disabled={add.isPending}>
              {add.isPending ? 'Checking…' : 'Add key'}
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => setAdding(false)}
              disabled={add.isPending}>
              Cancel
            </Button>
          </div>
        </form>
      )}
      <DeleteDialog
        isOpen={retiring !== undefined}
        onClose={() => setRetiring(undefined)}
        onConfirm={() => {
          if (retiring) retire.mutate(retiring);
        }}
        isDeleting={retire.isPending}
        title="Retire signing key"
        resourceName={retiring}
        descriptionText="Builds using this certificate will stop receiving signed updates. Retiring this key is permanent."
        action="retire"
        confirmButtonText="Retire key"
        isDeletingButtonText="Retiring…"
      />
    </div>
  );
}
