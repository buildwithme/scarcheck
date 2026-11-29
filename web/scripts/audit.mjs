#!/usr/bin/env node
// npm run audit [url] [-- audit flags]: runs the project-playbook audit against this site.
// URL defaults to SITE_URL. Audit location: WSA_AUDIT_DIR (default ~/dev/mine/project-playbook/tools/audit).
import { spawn } from 'node:child_process';
import { existsSync } from 'node:fs';
import os from 'node:os';
import path from 'node:path';
const dir = process.env.WSA_AUDIT_DIR || path.join(os.homedir(), 'dev/mine/project-playbook/tools/audit');
const run = path.join(dir, 'run.mjs');
if (!existsSync(run)) { console.error(`Audit not found at ${run}. Set WSA_AUDIT_DIR.`); process.exit(2); }
const args = process.argv.slice(2);
if (!args.some((a) => /^https?:\/\//.test(a))) {
  const url = process.env.SITE_URL; if (!url) { console.error('Pass a URL or set SITE_URL'); process.exit(2); }
  args.unshift(url);
}
if (!args.includes('--out-dir')) args.push('--out-dir', path.resolve('reports'));
spawn(process.execPath, [run, ...args], { stdio: 'inherit' }).on('exit', (c) => process.exit(c ?? 1));
