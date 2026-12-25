package emulator

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const npxShimScript = `#!/usr/bin/env node
const fs = require('node:fs');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const args = process.argv.slice(2);
let pkgSpec = '';
let rest = [];
for (let i = 0; i < args.length; i++) {
  const a = args[i];
  if (a === '-y' || a === '--yes' || a === '--no-install') continue;
  if ((a === '-p' || a === '--package') && i + 1 < args.length) {
    pkgSpec = args[++i];
    continue;
  }
  if (a.startsWith('--package=')) {
    pkgSpec = a.slice('--package='.length);
    continue;
  }
  rest = args.slice(i);
  break;
}
if (rest.length === 0) {
  console.error('kakt npx shim: missing command');
  process.exit(2);
}
const cmdName = rest[0];
const cmdArgs = rest.slice(1);

function stripVersion(spec) {
  if (!spec) return '';
  if (spec.startsWith('@')) {
    const slash = spec.indexOf('/');
    const at = slash >= 0 ? spec.indexOf('@', slash + 1) : -1;
    return at >= 0 ? spec.slice(0, at) : spec;
  }
  const at = spec.indexOf('@');
  return at >= 0 ? spec.slice(0, at) : spec;
}

const overridesPath = process.env.KAKT_GITHUB_PACKAGE_OVERRIDES || '';
let overrides = {};
if (overridesPath && fs.existsSync(overridesPath)) {
  overrides = JSON.parse(fs.readFileSync(overridesPath, 'utf8'));
}
const pkgName = stripVersion(pkgSpec) || cmdName;
const target = overrides[pkgName];
if (!target) {
  const npmRegistry = process.env.KAKT_NPM_REGISTRY || process.env.npm_config_registry || process.env.NPM_CONFIG_REGISTRY;
  if (npmRegistry) {
    const shimDir = path.resolve(path.dirname(process.argv[1]));
    const filteredPath = (process.env.PATH || '').split(path.delimiter).filter((d) => d && path.resolve(d) !== shimDir).join(path.delimiter);
    let realNpx = '';
    for (const dir of filteredPath.split(path.delimiter)) {
      const cand = path.join(dir, 'npx');
      try {
        fs.accessSync(cand, fs.constants.X_OK);
        realNpx = cand;
        break;
      } catch {}
    }
    if (realNpx) {
      const res = spawnSync(realNpx, process.argv.slice(2), {
        stdio: 'inherit',
        env: { ...process.env, PATH: filteredPath, npm_config_registry: npmRegistry, NPM_CONFIG_REGISTRY: npmRegistry },
      });
      process.exit(res.status === null ? 1 : res.status);
    }
  }
  console.error('kakt npx shim: offline npm disabled; declare "' + pkgName + '" under github.packageOverrides in kamarkat-emu.yaml');
  process.exit(1);
}

let binPath = target;
if (fs.existsSync(target) && fs.statSync(target).isDirectory()) {
  const pkgJsonPath = path.join(target, 'package.json');
  if (!fs.existsSync(pkgJsonPath)) {
    console.error('kakt npx shim: missing package.json in override dir ' + target);
    process.exit(1);
  }
  const pkg = JSON.parse(fs.readFileSync(pkgJsonPath, 'utf8'));
  let rel = '';
  if (typeof pkg.bin === 'string') rel = pkg.bin;
  else if (pkg.bin && typeof pkg.bin === 'object') rel = pkg.bin[cmdName] || Object.values(pkg.bin)[0] || '';
  if (!rel) {
    console.error('kakt npx shim: no bin entry "' + cmdName + '" in ' + pkgJsonPath);
    process.exit(1);
  }
  binPath = path.resolve(target, rel);
}

const isNodeScript = /\.(cjs|mjs|js)$/.test(binPath);
const res = isNodeScript
  ? spawnSync(process.execPath, [binPath, ...cmdArgs], { stdio: 'inherit', env: process.env })
  : spawnSync(binPath, cmdArgs, { stdio: 'inherit', env: process.env });
if (res.error) {
  console.error(res.error.message);
  process.exit(1);
}
process.exit(res.status == null ? 1 : res.status);
`

const orasShimScript = `#!/usr/bin/env node
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const ociRoot = process.env.KAKT_GITHUB_OCI_DIR;
if (!ociRoot) {
  console.error('kakt oras shim: KAKT_GITHUB_OCI_DIR is not set');
  process.exit(1);
}
const blobsDir = path.join(ociRoot, 'blobs', 'sha256');
const refsDir = path.join(ociRoot, 'refs');
fs.mkdirSync(blobsDir, { recursive: true });
fs.mkdirSync(refsDir, { recursive: true });

const args = process.argv.slice(2);
const sub = args[0] || '';

function sha256Hex(buf) {
  return crypto.createHash('sha256').update(buf).digest('hex');
}

function writeBlob(buf) {
  const hex = sha256Hex(buf);
  const dst = path.join(blobsDir, hex);
  if (!fs.existsSync(dst)) fs.writeFileSync(dst, buf);
  return { digest: 'sha256:' + hex, hex, size: buf.length };
}

function safeRefKey(ref) {
  return ref.replace(/[^A-Za-z0-9._-]/g, '_');
}

if (sub === 'login') {
  try { fs.readFileSync(0); } catch {}
  process.exit(0);
}

if (sub === 'push') {
  let ref = '';
  let artifactType = 'application/vnd.unknown.artifact.v1';
  let format = '';
  const annotations = {};
  const files = [];
  for (let i = 1; i < args.length; i++) {
    const a = args[i];
    if (a === '--artifact-type' && i + 1 < args.length) { artifactType = args[++i]; continue; }
    if (a === '--annotation' && i + 1 < args.length) {
      const kv = args[++i];
      const eq = kv.indexOf('=');
      if (eq > 0) annotations[kv.slice(0, eq)] = kv.slice(eq + 1);
      continue;
    }
    if (a === '--format' && i + 1 < args.length) { format = args[++i]; continue; }
    if (a.startsWith('-')) continue;
    if (!ref) { ref = a; continue; }
    files.push(a);
  }
  if (!ref) {
    console.error('oras push: missing target reference');
    process.exit(1);
  }
  const emptyConfig = writeBlob(Buffer.from('{}', 'utf8'));
  const layers = [];
  for (const spec of files) {
    const col = spec.lastIndexOf(':');
    const filePath = col > 0 ? spec.slice(0, col) : spec;
    const mediaType = col > 0 ? spec.slice(col + 1) : 'application/octet-stream';
    const raw = fs.readFileSync(filePath);
    const blob = writeBlob(raw);
    layers.push({
      mediaType,
      digest: blob.digest,
      size: blob.size,
      annotations: { 'org.opencontainers.image.title': filePath },
    });
  }
  const manifest = {
    schemaVersion: 2,
    mediaType: 'application/vnd.oci.image.manifest.v1+json',
    artifactType,
    config: {
      mediaType: 'application/vnd.oci.empty.v1+json',
      digest: emptyConfig.digest,
      size: emptyConfig.size,
    },
    layers,
    annotations,
  };
  const mBuf = Buffer.from(JSON.stringify(manifest), 'utf8');
  const mBlob = writeBlob(mBuf);
  const meta = JSON.stringify({ digest: mBlob.digest, size: mBlob.size });
  fs.writeFileSync(path.join(refsDir, safeRefKey(ref)), meta, 'utf8');
  const lastColon = ref.lastIndexOf(':');
  const lastSlash = ref.lastIndexOf('/');
  const repoOnly = lastColon > lastSlash ? ref.slice(0, lastColon) : ref;
  const fullRef = repoOnly + '@' + mBlob.digest;
  fs.writeFileSync(path.join(refsDir, safeRefKey(fullRef)), meta, 'utf8');
  if (format === 'json') {
    process.stdout.write(JSON.stringify({ digest: mBlob.digest, reference: fullRef }) + '\n');
  } else {
    process.stdout.write('Digest: ' + mBlob.digest + '\n');
  }
  process.exit(0);
}

if (sub === 'copy') {
  let src = '';
  let dstSpec = '';
  let toLayout = false;
  for (let i = 1; i < args.length; i++) {
    const a = args[i];
    if (a === '--to-oci-layout') { toLayout = true; continue; }
    if (a.startsWith('-')) continue;
    if (!src) { src = a; continue; }
    if (!dstSpec) { dstSpec = a; continue; }
  }
  if (!toLayout || !src || !dstSpec) {
    console.error('oras copy: expected <src> --to-oci-layout <dir[:tag]>');
    process.exit(1);
  }
  const refPath = path.join(refsDir, safeRefKey(src));
  let digest = '';
  if (fs.existsSync(refPath)) {
    digest = JSON.parse(fs.readFileSync(refPath, 'utf8')).digest;
  } else {
    const at = src.lastIndexOf('@sha256:');
    if (at >= 0) digest = src.slice(at + 1);
  }
  if (!digest || !digest.startsWith('sha256:')) {
    console.error('oras copy: digest not found for ' + src);
    process.exit(1);
  }
  const colon = dstSpec.lastIndexOf(':');
  const outDir = colon > 0 ? dstSpec.slice(0, colon) : dstSpec;
  const refTag = colon > 0 ? dstSpec.slice(colon + 1) : '';
  const mHex = digest.slice('sha256:'.length);
  const mRaw = fs.readFileSync(path.join(blobsDir, mHex));
  const manifest = JSON.parse(mRaw.toString('utf8'));
  const outBlobs = path.join(outDir, 'blobs', 'sha256');
  fs.mkdirSync(outBlobs, { recursive: true });
  fs.copyFileSync(path.join(blobsDir, mHex), path.join(outBlobs, mHex));
  const copyDigest = (d) => {
    if (!d || !d.startsWith('sha256:')) return;
    const h = d.slice('sha256:'.length);
    fs.copyFileSync(path.join(blobsDir, h), path.join(outBlobs, h));
  };
  if (manifest.config) copyDigest(manifest.config.digest);
  for (const l of manifest.layers || []) copyDigest(l.digest);
  fs.writeFileSync(path.join(outDir, 'oci-layout'), JSON.stringify({ imageLayoutVersion: '1.0.0' }), 'utf8');
  const entry = {
    mediaType: 'application/vnd.oci.image.manifest.v1+json',
    digest,
    size: mRaw.length,
  };
  if (refTag) entry.annotations = { 'org.opencontainers.image.ref.name': refTag };
  fs.writeFileSync(
    path.join(outDir, 'index.json'),
    JSON.stringify({ schemaVersion: 2, mediaType: 'application/vnd.oci.image.index.v1+json', manifests: [entry] }),
    'utf8',
  );
  process.exit(0);
}

console.error('kakt oras shim: unsupported subcommand ' + sub);
process.exit(1);
`

const ghShimScript = `#!/usr/bin/env node
const fs = require('node:fs');
const path = require('node:path');

const args = process.argv.slice(2);
if (args[0] !== 'release' || args[1] !== 'create') {
  console.error('kakt gh shim: unsupported command ' + args.join(' '));
  process.exit(1);
}
let tag = '';
let target = '';
let title = '';
let notesFile = '';
let notes = '';
let repoOverride = '';
const assets = [];
for (let i = 2; i < args.length; i++) {
  const a = args[i];
  if ((a === '--repo' || a === '-R') && i + 1 < args.length) { repoOverride = args[++i]; continue; }
  if (a === '--target' && i + 1 < args.length) { target = args[++i]; continue; }
  if (a === '--title' && i + 1 < args.length) { title = args[++i]; continue; }
  if (a === '--notes-file' && i + 1 < args.length) { notesFile = args[++i]; continue; }
  if ((a === '--notes' || a === '-n') && i + 1 < args.length) { notes = args[++i]; continue; }
  if (a === '--draft' || a === '--prerelease' || a === '--generate-notes' || a === '--verify-tag') continue;
  if (a.startsWith('-')) continue;
  if (!tag) { tag = a; continue; }
  assets.push(a);
}
if (!tag) {
  console.error('gh release create: missing tag');
  process.exit(1);
}
if (notesFile) notes = fs.readFileSync(notesFile, 'utf8');
const apiBase = (process.env.GITHUB_API_URL || '').replace(/\/+$/, '');
const repo = repoOverride || process.env.GITHUB_REPOSITORY || '';
const token = process.env.GH_TOKEN || process.env.GITHUB_TOKEN || '';
if (!apiBase || !repo) {
  console.error('gh release create: GITHUB_API_URL and GITHUB_REPOSITORY are required');
  process.exit(1);
}
(async () => {
  const headers = {
    'content-type': 'application/json',
    'accept': 'application/vnd.github+json',
    ...(token ? { 'authorization': 'Bearer ' + token } : {}),
  };
  const createRes = await fetch(apiBase + '/repos/' + repo + '/releases', {
    method: 'POST',
    headers,
    body: JSON.stringify({
      tag_name: tag,
      target_commitish: target || process.env.GITHUB_SHA || 'main',
      name: title || tag,
      body: notes,
      draft: true,
      prerelease: false,
    }),
  });
  if (!createRes.ok) {
    console.error('gh release create failed: ' + createRes.status + ' ' + await createRes.text());
    process.exit(1);
  }
  const rel = await createRes.json();
  for (const spec of assets) {
    const hashIdx = spec.indexOf('#');
    const file = hashIdx >= 0 ? spec.slice(0, hashIdx) : spec;
    const label = hashIdx >= 0 ? spec.slice(hashIdx + 1) : '';
    const bytes = fs.readFileSync(file);
    const name = label || path.basename(file);
    const upRes = await fetch(apiBase + '/repos/' + repo + '/releases/' + rel.id + '/assets?name=' + encodeURIComponent(name), {
      method: 'POST',
      headers: {
        'content-type': 'application/octet-stream',
        ...(token ? { 'authorization': 'Bearer ' + token } : {}),
      },
      body: bytes,
    });
    if (!upRes.ok) {
      console.error('gh asset upload failed: ' + upRes.status + ' ' + await upRes.text());
      process.exit(1);
    }
  }
  const pubRes = await fetch(apiBase + '/repos/' + repo + '/releases/' + rel.id, {
    method: 'PATCH',
    headers,
    body: JSON.stringify({ draft: false }),
  });
  if (!pubRes.ok) {
    console.error('gh release publish failed: ' + pubRes.status + ' ' + await pubRes.text());
    process.exit(1);
  }
  const finalRel = await pubRes.json();
  process.stdout.write((finalRel.html_url || '') + '\n');
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

func writeGitHubShims(baseDir string, packageOverrides map[string]string) (shimsDir, ociDir, overridesFile string, err error) {
	shimsDir = filepath.Join(baseDir, "shims")
	ociDir = filepath.Join(baseDir, "oci")
	overridesFile = filepath.Join(baseDir, "package-overrides.json")
	if err = os.MkdirAll(shimsDir, 0o755); err != nil {
		return "", "", "", fmt.Errorf("creating github shims dir: %w", err)
	}
	if err = os.MkdirAll(ociDir, 0o755); err != nil {
		return "", "", "", fmt.Errorf("creating github oci dir: %w", err)
	}
	if packageOverrides == nil {
		packageOverrides = map[string]string{}
	}
	if err = writeGitHubPackageOverrides(overridesFile, packageOverrides); err != nil {
		return "", "", "", err
	}
	files := map[string]string{
		"npx":  npxShimScript,
		"oras": orasShimScript,
		"gh":   ghShimScript,
	}
	for name, content := range files {
		if err = os.WriteFile(filepath.Join(shimsDir, name), []byte(content), 0o755); err != nil {
			return "", "", "", fmt.Errorf("writing %s shim: %w", name, err)
		}
	}
	return shimsDir, ociDir, overridesFile, nil
}

func writeGitHubPackageOverrides(overridesFile string, packageOverrides map[string]string) error {
	if packageOverrides == nil {
		packageOverrides = map[string]string{}
	}
	rawOv, err := json.MarshalIndent(packageOverrides, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(overridesFile, rawOv, 0o600); err != nil {
		return fmt.Errorf("writing package overrides: %w", err)
	}
	return nil
}
