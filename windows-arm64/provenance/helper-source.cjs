const fs = require('node:fs');
const path = require('node:path');
const { createHash } = require('node:crypto');

function sourceEntries(manifest) {
  if (!Array.isArray(manifest?.files) || manifest.files.length === 0 || manifest.files.length > 10000)
    throw new Error('helper-source-manifest');
  const seen = new Set();
  for (const file of manifest.files) {
    if (
      typeof file.path !== 'string' ||
      /[\\:\0]/.test(file.path) ||
      file.path.startsWith('/') ||
      file.path.split('/').some((part) => !part || part === '.' || part === '..') ||
      seen.has(file.path.toLowerCase())
    )
      throw new Error('helper-source-path');
    seen.add(file.path.toLowerCase());
    if (
      !/^[a-f0-9]{40}$/.test(file.sha) ||
      !Number.isSafeInteger(file.size) ||
      file.size < 0 ||
      file.size > 10 * 1024 * 1024
    )
      throw new Error('helper-source-manifest');
  }
  return manifest.files;
}
function readVerifiedSource(root, file) {
  const absolute = path.resolve(root);
  let current = path.parse(absolute).root;
  for (const part of path.relative(current, absolute).split(path.sep).filter(Boolean)) {
    current = path.join(current, part);
    const stat = fs.lstatSync(current);
    if (!stat.isDirectory() || stat.isSymbolicLink()) throw new Error('helper-source-linked-parent');
  }
  for (const part of file.path.split('/')) {
    current = path.join(current, part);
    if (fs.lstatSync(current).isSymbolicLink()) throw new Error('helper-source-linked-parent');
  }
  const stat = fs.lstatSync(current);
  if (!stat.isFile() || stat.size !== file.size) throw new Error('helper-source-hash');
  const bytes = fs.readFileSync(current);
  const hash = createHash('sha1')
    .update(Buffer.from('blob ' + bytes.length + '\0'))
    .update(bytes)
    .digest('hex');
  if (hash !== file.sha) throw new Error('helper-source-hash');
  return bytes;
}
function verifySourceTree(root, manifest) {
  const files = sourceEntries(manifest);
  for (const file of files) readVerifiedSource(root, file);
  return files.length;
}
function copyVerifiedSource(root, manifest, destination) {
  const files = sourceEntries(manifest);
  if (fs.readdirSync(destination).length !== 0) throw new Error('helper-source-stage-not-empty');
  for (const file of files) {
    const bytes = readVerifiedSource(root, file);
    const target = path.join(destination, ...file.path.split('/'));
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.writeFileSync(target, bytes, { flag: 'wx' });
  }
  return files.length;
}
function verifyPatch(file, expected) {
  const hash = createHash('sha256').update(fs.readFileSync(file)).digest('hex');
  if (!/^[a-f0-9]{64}$/.test(expected) || hash !== expected) throw new Error('helper-patch-hash');
  return hash;
}
module.exports = { verifySourceTree, copyVerifiedSource, verifyPatch };
