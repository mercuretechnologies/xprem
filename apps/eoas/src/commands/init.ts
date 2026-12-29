import { ExpoConfig } from '@expo/config';
import { Command } from '@oclif/core';
import fs from 'fs-extra';
import path from 'path';

import {
  createOrModifyExpoConfigAsync,
  getExpoConfigUpdateUrl,
  getPrivateExpoConfigAsync,
} from '../lib/expoConfig';
import Log from '../lib/log';
import { ora } from '../lib/ora';
import { isExpoInstalled } from '../lib/package';
import { confirmAsync, promptAsync } from '../lib/prompts';
import { ensurePrivateKeyIgnored, isValidUpdateUrl } from '../lib/utils';

// A certificate does not carry its key ID. The one already configured keeps
// its ID; the dashboard names a download certificate-<key ID>.pem.
function initialCodeSigningKeyId(
  projectDir: string,
  config: ExpoConfig,
  certificatePath: string
): string {
  const configuredPath = config.updates?.codeSigningCertificate;
  if (
    configuredPath &&
    path.resolve(projectDir, configuredPath) === path.resolve(projectDir, certificatePath)
  ) {
    return config.updates?.codeSigningMetadata?.keyid ?? 'main';
  }
  return /(?:^|[\\/])certificate-([\w-]+)\.pem$/.exec(certificatePath)?.[1] ?? 'main';
}

export default class Init extends Command {
  static override args = {};
  static override description = 'Configure your existing expo project with xprem';
  static override examples = ['<%= config.bin %> <%= command.id %>'];
  static override flags = {};
  public async run(): Promise<void> {
    const projectDir = process.cwd();
    const hasExpo = isExpoInstalled(projectDir);
    if (!hasExpo) {
      Log.error('Expo is not installed in this project. Please install Expo first.');
      return;
    }
    const config = await getPrivateExpoConfigAsync(projectDir);
    if (!config) {
      Log.error(
        'Could not find Expo config in this project. Please make sure you have an Expo config.'
      );
      return;
    }
    const detectedAppId = (config.extra as { eas?: { projectId?: string } } | undefined)?.eas
      ?.projectId;
    const { appId } = await promptAsync({
      message:
        'Enter the project id for this project (sent as the expo-app-id header).\n' +
        '  See https://mercure-technologies.gitbook.io/xprem/stateless-mode/getting-started for details.',
      name: 'appId',
      type: 'text',
      initial: detectedAppId,
      validate: v => !!v,
    });
    const { updateUrl: promptedUrl } = await promptAsync({
      message:
        'Enter the URL of your update server (ex: https://customota.com or https://api.example.com/ota)',
      name: 'updateUrl',
      type: 'text',
      initial: (getExpoConfigUpdateUrl(config) || '').replace(/\/manifest$/, ''),
      validate: v => {
        return !!v && isValidUpdateUrl(v);
      },
    });
    let manifestEndpoint = `${promptedUrl.replace(/\/+$/, '')}/manifest`;
    const updateUrl = getExpoConfigUpdateUrl(config);
    if (updateUrl && !updateUrl.includes('expo.dev')) {
      const confirmed = await confirmAsync({
        message: `Expo config already has an update URL set to ${updateUrl}. Do you want to replace it?`,
        name: 'replace',
        type: 'confirm',
      });
      if (!confirmed) {
        manifestEndpoint = updateUrl;
      }
    }
    const confirmed = await confirmAsync({
      message: 'Do you have already generated your certificates for code signing?',
      name: 'certificates',
      type: 'confirm',
    });
    if (!confirmed) {
      Log.fail(
        'You need your certificate first: generate one with npx eoas generate-certs, or download the certificate of a signing key from the dashboard (App info → Signing keys)'
      );
      return;
    }
    const { codeSigningCertificatePath } = await promptAsync({
      message: 'Enter the path to your code signing certificate (ex: ./certs/certificate.pem)',
      name: 'codeSigningCertificatePath',
      type: 'text',
      initial: './certs/certificate.pem',
      validate: v => {
        try {
          const fullPath = path.resolve(projectDir, v);
          // eslint-disable-next-line
          const fileExists = fs.existsSync(fullPath);
          if (!fileExists) {
            Log.newLine();
            Log.error('File does not exist');
            return false;
          }
          // eslint-disable-next-line
          const key = fs.readFileSync(fullPath, 'utf8');
          if (!key) {
            Log.error('Empty key');
            return false;
          }
          return true;
        } catch {
          return false;
        }
      },
    });
    const { codeSigningKeyId } = await promptAsync({
      message:
        'Enter the key ID of this certificate: main, or the ID the dashboard shows for a key generated there or added there from a secret manager or a key management service.\n' +
        '  A build that asks for another key ID never accepts an update.',
      name: 'codeSigningKeyId',
      type: 'text',
      initial: initialCodeSigningKeyId(projectDir, config, codeSigningCertificatePath),
      // Also what keeps the ID from breaking out of the expression below.
      validate: v => /^[\w-]+$/.test(v),
    });
    // The code signing fields are guarded so the dev server can run without the
    // private key: DISABLE_CODE_SIGNING=true expo start --dev-client. The strings
    // are emitted as raw expressions by createOrModifyExpoConfigAsync.
    const newUpdateConfig = {
      url: manifestEndpoint,
      codeSigningMetadata: `process.env.DISABLE_CODE_SIGNING ? undefined : { keyid: '${codeSigningKeyId}', alg: 'rsa-v1_5-sha256' }`,
      codeSigningCertificate: `process.env.DISABLE_CODE_SIGNING ? undefined : '${codeSigningCertificatePath
        .replace(/\\/g, '\\\\')
        .replace(/'/g, "\\'")}'`,
      enabled: true,
      // Branch surfing: a build on a channel that allows it can be pointed at
      // another branch at runtime, and expo-updates only accepts an override for
      // header keys that already existed at build time — so these have to be
      // declared here even when the value is empty. Dropping one of them does not
      // disable the feature, it strips that header from every poll for the rest of
      // the install; the picker refuses to appear rather than let that happen.
      requestHeaders: {
        'expo-channel-name': {
          __comment: 'Declare as a literal if you surf branches: see xprem-branch below.',
          value: 'process.env.RELEASE_CHANNEL',
        },
        'expo-app-id': appId,
        'xprem-branch': {
          __comment: 'Branch surfing — the branch to serve; empty means the channel decides.',
          value: '',
        },
      },
    };
    const updateConfigSpinner = ora('Updating Expo config').start();
    try {
      await createOrModifyExpoConfigAsync(projectDir, {
        updates: newUpdateConfig,
      });
      updateConfigSpinner.succeed(
        'Expo config successfully updated do not forget to format the file with prettier or eslint'
      );
    } catch (e) {
      updateConfigSpinner.fail('Failed to update Expo config');
      Log.error(e);
    }
    ensurePrivateKeyIgnored(projectDir);
  }
}
