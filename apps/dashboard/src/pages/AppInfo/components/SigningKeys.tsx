import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Button } from '@/components/ui/button';
import { DeleteDialog } from '@/components/ui/delete-dialog';
import { useAppPermission } from '@/ee/lib/PermissionsContext';
import { useToast } from '@/hooks/use-toast';
import { api, describeApiError } from '@/lib/api';

export function SigningKeys({
  appId,
  databaseManaged,
}: {
  appId: string;
  databaseManaged: boolean;
}) {
  const canRead = useAppPermission('certificate:read', 'admin-only');
  const canManage = useAppPermission('certificate:manage', 'admin-only') && databaseManaged;
  const { toast } = useToast();
  const queryClient = useQueryClient();
  const queryKey = ['signingKeys', appId];
  const keys = useQuery({ queryKey, queryFn: () => api.listSigningKeys(appId) });
  const [retiring, setRetiring] = useState<string>();
  const reportError = (error: unknown) =>
    toast({ ...describeApiError(error, 'Signing key request failed'), variant: 'destructive' });

  const generate = useMutation({
    mutationFn: () => api.generateSigningKey(appId),
    onSuccess: ({ keyId }) => {
      toast({ title: 'Signing key generated', description: keyId });
      return queryClient.invalidateQueries({ queryKey });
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
    onSettled: () => queryClient.invalidateQueries({ queryKey }),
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
            <code className="select-all break-all text-xs">{id}</code>
            <div className="flex gap-2">
              {canRead && (
                <Button variant="outline" size="sm" onClick={() => download(id)}>
                  Download certificate
                </Button>
              )}
              {canManage && keys.data.length > 1 && (
                <Button variant="ghost" size="sm" onClick={() => setRetiring(id)}>
                  Retire
                </Button>
              )}
            </div>
          </li>
        ))}
      </ul>
      {canManage && (
        <Button size="sm" onClick={() => generate.mutate()} disabled={generate.isPending}>
          {generate.isPending ? 'Generating…' : 'Generate signing key'}
        </Button>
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
        confirmButtonText="Retire key"
        isDeletingButtonText="Retiring…"
      />
    </div>
  );
}
