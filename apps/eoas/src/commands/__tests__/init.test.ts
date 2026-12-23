// The key ID the init command writes next to the certificate. The two are a
// pair: a build that embeds a rotated certificate but asks for "main" never
// accepts an update, and only a new native build repairs it. Prompts and the
// config writer are stubbed, the answers come from the test.
import fs from 'fs-extra';
import os from 'os';
import path from 'path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { createOrModifyExpoConfigAsync, getPrivateExpoConfigAsync } from '../../lib/expoConfig';
import { confirmAsync, promptAsync } from '../../lib/prompts';
import Init from '../init';

vi.mock('../../lib/prompts', () => ({
  promptAsync: vi.fn(),
  confirmAsync: vi.fn(),
}));
vi.mock('../../lib/package', () => ({ isExpoInstalled: () => true }));
vi.mock('../../lib/expoConfig', () => ({
  getPrivateExpoConfigAsync: vi.fn(),
  getExpoConfigUpdateUrl: () => undefined,
  createOrModifyExpoConfigAsync: vi.fn(),
}));

const eoasRoot = path.resolve(__dirname, '../../..');

let projectDir: string;
// What the operator types; an absent key ID accepts the suggested one.
let answers: Record<string, string>;

function keyIdQuestion(): any {
  return vi
    .mocked(promptAsync)
    .mock.calls.map(([questions]) => (Array.isArray(questions) ? questions[0] : questions))
    .find(question => question.name === 'codeSigningKeyId');
}

function writtenCodeSigningMetadata(): unknown {
  const [, exp] = vi.mocked(createOrModifyExpoConfigAsync).mock.calls[0];
  // eslint-disable-next-line no-new-func
  return new Function('process', `return ${exp.updates.codeSigningMetadata}`)({ env: {} });
}

async function runInit(certificatePath: string): Promise<void> {
  // eslint-disable-next-line node/no-sync
  fs.outputFileSync(path.join(projectDir, certificatePath), 'CERTIFICATE');
  answers = { ...answers, codeSigningCertificatePath: certificatePath };
  await Init.run([], eoasRoot);
}

describe('init command', () => {
  beforeEach(() => {
    // eslint-disable-next-line node/no-sync
    projectDir = fs.mkdtempSync(path.join(os.tmpdir(), 'eoas-init-'));
    answers = { appId: 'my-app', updateUrl: 'https://ota.example.com' };
    vi.spyOn(process, 'cwd').mockReturnValue(projectDir);
    vi.mocked(getPrivateExpoConfigAsync).mockResolvedValue({ name: 'demo', slug: 'demo' });
    vi.mocked(confirmAsync).mockResolvedValue(true);
    vi.mocked(promptAsync).mockImplementation(async (questions: any) => {
      const question = Array.isArray(questions) ? questions[0] : questions;
      return { [question.name]: answers[question.name] ?? question.initial };
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.clearAllMocks();
    // eslint-disable-next-line node/no-sync
    fs.removeSync(projectDir);
  });

  it('writes main for a certificate that names no key', async () => {
    await runInit('./certs/certificate.pem');

    expect(writtenCodeSigningMetadata()).toEqual({ keyid: 'main', alg: 'rsa-v1_5-sha256' });
  });

  it('suggests the key ID the dashboard put in the file name', async () => {
    const keyId = '0b6f3c1e-7f0a-4c57-9d3e-2a1b4c5d6e7f';

    await runInit(`./certs/certificate-${keyId}.pem`);

    expect(keyIdQuestion().initial).toBe(keyId);
    expect(writtenCodeSigningMetadata()).toEqual({ keyid: keyId, alg: 'rsa-v1_5-sha256' });
  });

  it('keeps the key ID of the certificate that is already configured', async () => {
    vi.mocked(getPrivateExpoConfigAsync).mockResolvedValue({
      name: 'demo',
      slug: 'demo',
      updates: {
        codeSigningCertificate: './certs/rotated.pem',
        codeSigningMetadata: { keyid: 'next', alg: 'rsa-v1_5-sha256' },
      },
    });

    // Another spelling of the configured path is still the same certificate.
    await runInit('certs/rotated.pem');

    expect(writtenCodeSigningMetadata()).toEqual({ keyid: 'next', alg: 'rsa-v1_5-sha256' });
  });

  it('trusts the configured key ID over the file name of an unchanged certificate', async () => {
    vi.mocked(getPrivateExpoConfigAsync).mockResolvedValue({
      name: 'demo',
      slug: 'demo',
      updates: {
        codeSigningCertificate: './certs/certificate-production.pem',
        codeSigningMetadata: { keyid: 'main', alg: 'rsa-v1_5-sha256' },
      },
    });

    await runInit('./certs/certificate-production.pem');

    expect(keyIdQuestion().initial).toBe('main');
  });

  it('does not carry the configured key ID over to another certificate', async () => {
    vi.mocked(getPrivateExpoConfigAsync).mockResolvedValue({
      name: 'demo',
      slug: 'demo',
      updates: {
        codeSigningCertificate: './certs/rotated.pem',
        codeSigningMetadata: { keyid: 'next', alg: 'rsa-v1_5-sha256' },
      },
    });

    await runInit('./certs/certificate.pem');

    expect(keyIdQuestion().initial).toBe('main');
  });

  it('writes the key ID the operator entered, and refuses one that is not an ID', async () => {
    answers.codeSigningKeyId = 'next';

    await runInit('./certs/certificate.pem');

    expect(writtenCodeSigningMetadata()).toEqual({ keyid: 'next', alg: 'rsa-v1_5-sha256' });
    const { validate } = keyIdQuestion();
    expect(validate('next')).toBe(true);
    expect(validate("main' }, x: { y: '")).toBe(false);
    expect(validate('')).toBe(false);
  });
});
