#!/usr/bin/env node
// Build the optional, locally served RFB viewer. The normal chat never imports it.
import { build, version as esbuildVersion } from 'esbuild';
import { readFile, writeFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const check = process.argv.includes('--check');
if (process.argv.slice(2).some(arg => arg !== '--check')) throw new Error('Usage: node scripts/build-novnc.mjs [--check]');
const read = file => readFile(path.join(root, file), 'utf8');
const lib = 'node_modules/@novnc/novnc/';
const metadata = JSON.parse(await read(lib + 'package.json'));
const pins = JSON.parse(await read('package.json')).devDependencies;
if (metadata.version !== '1.7.0' || metadata.version !== pins[metadata.name] || esbuildVersion !== pins.esbuild ||
    !(await read(lib + 'vendor/pako/README.md')).includes('based on pako version 1.0.3.')) {
  throw new Error('Install pinned dependencies with npm ci or review new noVNC code and licenses.');
}

// Keep the chat's strict CSP. Render JPEG/PNG patches through revocable blob
// URLs and use noVNC's existing canvas cursor. Negotiate only the messages
// understood by the restricted worker relay, never a shared clipboard.
const patches = new Map([
  ['display.js', [['img.src = "data: " + mime + ";base64," + Base64.encode(arr);',
    `const url = URL.createObjectURL(new Blob([arr], {type:mime}));
     img.onload = img.onerror = () => URL.revokeObjectURL(url);
     img.src = url;`]]],
  ['util/cursor.js', [['const useFallback = !supportsCursorURIs || isTouchDevice;', 'const useFallback = true;']]],
  ['util/browser.js', [['supportsWebCodecsH264Decode = await _checkWebCodecsH264DecodeSupport();', '']]],
  ['rfb.js', [
    ...['QEMUExtendedKeyEvent', 'QEMULedEvent', 'ExtendedDesktopSize', 'Xvp', 'Fence', 'VMwareCursor',
        'ContinuousUpdates', 'DesktopName', 'ExtendedClipboard', 'ExtendedMouseButtons']
      .map(name => ['encs.push(encodings.pseudoEncoding' + name + ');', '']),
    ['encs.push(encodings.encodingTightPNG);', ''],
    ['encs.push(encodings.encodingJPEG);', ''],
  ]],
]);

const file = 'internal/admin/static/webui-novnc.js';
const bundle = await build({
  absWorkingDir: root, entryPoints: [lib + 'core/rfb.js'], outfile: file,
  platform: 'browser', format: 'esm', target: 'es2020', bundle: true, minify: true,
  write: false, metafile: true, legalComments: 'external',
  banner: {js: `/*! noVNC ${metadata.version} · MPL-2.0 · Twarm modifications in scripts/build-novnc.mjs · see webui-novnc-LICENSE.txt */`},
  plugins: [{
    name: 'twarm-rfb',
    setup(builder) {
      builder.onLoad({filter: /\/novnc\/core\/.*\.js$/}, async args => {
        const name = path.relative(path.join(root, lib, 'core'), args.path);
        if (!patches.has(name)) return;
        let contents = await readFile(args.path, 'utf8');
        for (const [before, after] of patches.get(name)) {
          if (contents.split(before).length !== 2) throw new Error('Review noVNC changes in ' + name);
          contents = contents.replace(before, after);
        }
        patches.delete(name);
        return {contents};
      });
    }
  }],
});
if (patches.size || Object.keys(bundle.metafile.inputs).some(name => !name.startsWith(lib)) || bundle.metafile.outputs[file].imports.length) {
  throw new Error('Unexpected viewer dependency or missed adaptation.');
}
const script = bundle.outputFiles.find(entry => entry.path.endsWith('.js'));
const notices = [
  'Twarm Interactive Browser · noVNC ' + metadata.version + ' · MPL-2.0',
  'Original source: https://registry.npmjs.org/@novnc/novnc/-/novnc-' + metadata.version + '.tgz',
  'Local modifications for CSP and protocol negotiation are in scripts/build-novnc.mjs\n' +
    'in the matching Twarm release at https://github.com/arizzi74/Twarm/releases',
  ...await Promise.all(['LICENSE.txt', 'AUTHORS', 'docs/LICENSE.MPL-2.0', 'docs/LICENSE.BSD-2-Clause',
    'docs/LICENSE.BSD-3-Clause', 'vendor/pako/LICENSE'].map(name => read(lib + name))),
  (await read(lib + 'core/crypto/des.js')).split('*/')[0] + '*/',
  bundle.outputFiles.find(entry => entry.path.endsWith('.LEGAL.txt'))?.text || '',
].join('\n\n').replace(/[ \t]+$/gm, '').trimEnd() + '\n';
const inventory = JSON.stringify({schema: 1, packages: [
  {name: metadata.name, version: metadata.version, prebundled: false},
  {name: 'pako', version: '1.0.3', prebundled: true},
]}, null, 2) + '\n';
for (const [name, content] of [[file, script.contents], [file.replace('.js', '-LICENSE.txt'), notices],
                               [file.replace('.js', '-dependencies.json'), inventory]]) {
  const dest = path.join(root, name);
  if (!check) await writeFile(dest, content);
  else if (!(await readFile(dest)).equals(Buffer.from(content))) throw new Error(name + ' is out of date. Run npm run build:novnc.');
}
console.log(`noVNC ${metadata.version} · ${script.contents.length} bytes · ${check ? 'verified' : 'built'}`);
