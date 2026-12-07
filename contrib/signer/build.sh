#!/bin/sh
# Builds the pay page's remote signer: internal/web/signer.js and the licences
# of what is in it, internal/web/signer.LICENSES.txt. Needs node and npm.
# The versions are pinned in package.json and package-lock.json; no install
# script of any package is run.
set -eu
cd "$(dirname "$0")"
npm ci --ignore-scripts --no-audit --no-fund
node_modules/.bin/esbuild signer.src.js --bundle --format=esm --minify --target=es2020 \
  --legal-comments=none --metafile=meta.json --outfile=../../internal/web/signer.js
node - <<'JS'
// the licence of every package that has code in the bundle
const fs = require('node:fs'), path = require('node:path');
const meta = JSON.parse(fs.readFileSync('meta.json'));
const pkgs = new Set(), file = {};
for (const f of Object.keys(Object.values(meta.outputs)[0].inputs)) {
  const m = f.match(/^(.*node_modules\/(?:@[^/]+\/)?[^/]+)\//);
  if (m) { pkgs.add(m[1]); file[m[1]] = f; }
}
let out = 'signer.js is built by contrib/signer/build.sh from these packages.\n';
for (const dir of [...pkgs].sort()) {
  const p = JSON.parse(fs.readFileSync(path.join(dir, 'package.json')));
  const lic = fs.readdirSync(dir).find(n => /^(licen[sc]e|unlicense|copying)/i.test(n));
  // a package without a licence file: the notice at the top of its source
  const text = lic ? fs.readFileSync(path.join(dir, lic), 'utf8')
    : (fs.readFileSync(file[dir], 'utf8').match(/^(?:\/\/.*\n)+/) || [''])[0].replace(/^\/\/-*[ ]?/gm, '');
  if (!/licen[sc]e/i.test(text)) throw new Error('no licence found for ' + dir);
  out += `\n${'='.repeat(72)}\n${p.name} ${p.version} (${p.license})\n${'='.repeat(72)}\n\n` + text.trim() + '\n';
}
fs.writeFileSync('../../internal/web/signer.LICENSES.txt', out);
console.log([...pkgs].sort().map(d => d.replace(/^.*node_modules\//, '')).join(' '));
JS
rm meta.json
ls -l ../../internal/web/signer.js
sha256sum ../../internal/web/signer.js
