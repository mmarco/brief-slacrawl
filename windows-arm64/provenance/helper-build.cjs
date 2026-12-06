const fs = require('node:fs');
const path = require('node:path');
const os = require('node:os');
const { pathToFileURL } = require('node:url');
const { requireArm64 } = require('./native-artifact.cjs');
const { verifySourceTree, copyVerifiedSource, verifyPatch } = require('./helper-source.cjs');

const project = path.resolve(__dirname, '../..');
function nativeGit() {
  for (const entry of (process.env.PATH || '').split(';').filter(Boolean)) {
    const file = path.join(entry.replace(/^"|"$/g, ''), 'git.exe');
    if (!fs.existsSync(file)) continue;
    if (requireArm64(file).arch === 'arm64') return file;
  }
  throw new Error('helper-build-native-git-missing');
}
function readJson(file) {
  return JSON.parse(fs.readFileSync(path.join(project, file), 'utf8'));
}
function ensureDirectory(directory) {
  const absolute = path.resolve(directory);
  let current = path.parse(absolute).root;
  for (const part of path.relative(current, absolute).split(path.sep).filter(Boolean)) {
    current = path.join(current, part);
    if (!fs.existsSync(current)) fs.mkdirSync(current);
    const stat = fs.lstatSync(current);
    if (!stat.isDirectory() || stat.isSymbolicLink()) throw new Error('helper-build-linked-directory');
  }
}
async function buildHelper(source, helper = 'wacli') {
  if (!['wacli', 'slacrawl'].includes(helper)) throw new Error('helper-build-unknown-helper');
  if (process.platform !== 'win32' || process.arch !== 'arm64')
    throw new Error('helper-build-requires-native-windows-arm64');
  const recipe = readJson('resources/windows-helpers/' + helper + '.build.lock.json');
  const manifest = readJson(recipe.sourceManifest);
  const toolchain = readJson(recipe.toolchainLock);
  const tools = path.join(os.homedir(), '.local/share/brief-dev');
  const go = path.join(tools, recipe.goRelativePath);
  const cgo = recipe.cgoEnabled ?? true;
  const cc = cgo ? path.join(tools, recipe.ccRelativePath) : null;
  const cxx = cgo ? path.join(tools, recipe.cxxRelativePath) : null;
  for (const [file, expected] of [
    [go, toolchain.verifiedExecutables.go.sha256],
    ...(cgo
      ? [
          [cc, toolchain.verifiedExecutables.cc.sha256],
          [cxx, toolchain.verifiedExecutables.cxx.sha256],
        ]
      : []),
  ]) {
    if (requireArm64(file).sha256 !== expected) throw new Error('helper-build-tool-hash');
  }
  const git = nativeGit();
  const patch = path.join(project, recipe.patch.path);
  verifyPatch(patch, recipe.patch.sha256);
  verifySourceTree(source, manifest);
  const workspace = fs.mkdtempSync(path.join(os.tmpdir(), 'brief-' + helper + '-native-build-'));
  const stage = path.join(workspace, 'source');
  const temporary = path.join(workspace, 'temp');
  fs.mkdirSync(stage);
  fs.mkdirSync(temporary);
  require('esbuild').buildSync({
    entryPoints: [path.join(project, 'src/shared/node/ownedProcess.ts')],
    outfile: path.join(workspace, 'owned-process.cjs'),
    platform: 'node',
    format: 'cjs',
    bundle: true,
    packages: 'external',
    define: {
      'import.meta.url': JSON.stringify(pathToFileURL(path.join(project, 'src/shared/node/ownedProcess.ts')).href),
    },
  });
  const { startOwnedProcess } = require(path.join(workspace, 'owned-process.cjs'));
  const env = {};
  for (const key of ['SystemRoot', 'WINDIR', 'COMSPEC', 'PATHEXT']) if (process.env[key]) env[key] = process.env[key];
  Object.assign(env, {
    PATH: (cc ? path.dirname(cc) + ';' : '') + path.dirname(go) + ';' + path.join(process.env.SystemRoot, 'System32'),
    HOME: workspace,
    USERPROFILE: workspace,
    APPDATA: workspace,
    LOCALAPPDATA: workspace,
    TEMP: temporary,
    TMP: temporary,
    GOROOT: path.dirname(path.dirname(go)),
    GOENV: 'off',
    GOTELEMETRY: 'off',
    GOTOOLCHAIN: 'local',
    GOWORK: 'off',
    GOOS: 'windows',
    GOARCH: 'arm64',
    GOARM64: 'v8.0',
    CGO_ENABLED: cgo ? '1' : '0',
    GOFLAGS: '-mod=readonly',
    ...(cgo ? { CC: cc, CXX: cxx, CGO_CFLAGS: toolchain.build.cgoCflags } : {}),
    GOPATH: path.join(tools, 'cache/go'),
    GOCACHE: path.join(tools, 'cache/go-build/1.27.3'),
    GOMAXPROCS: '4',
  });
  async function run(file, args, cwd) {
    const owner = startOwnedProcess({ file, args, cwd, env });
    owner.child.stdin.end();
    owner.child.stdout.pipe(process.stderr);
    owner.child.stderr.pipe(process.stderr);
    let cancelled = false;
    const cancel = () => {
      cancelled = true;
      void owner.terminate();
    };
    const timeout = setTimeout(cancel, 1200000);
    process.once('SIGINT', cancel);
    process.once('SIGTERM', cancel);
    try {
      const result = await owner.result;
      if (result.error || result.code !== 0 || cancelled) throw new Error('helper-build-child-failed');
    } finally {
      clearTimeout(timeout);
      process.removeListener('SIGINT', cancel);
      process.removeListener('SIGTERM', cancel);
    }
  }
  try {
    copyVerifiedSource(source, manifest, stage);
    // Git applies only the reviewed, hash-checked patch in this owned temp source.
    // Disable checkout EOL conversion so the resulting bytes match the recipe.

    await run(
      git,
      ['-c', 'core.autocrlf=false', '-C', stage, 'apply', '--no-index', '--whitespace=error-all', patch],
      workspace,
    );
    const patched = new Map(manifest.files.map((file) => [file.path, file]));
    for (const file of recipe.patchedFiles) patched.set(file.path, file);
    verifySourceTree(stage, { files: [...patched.values()] });
    const output = path.join(workspace, recipe.binaryRelativePath);
    await run(
      go,
      [
        'build',
        '-p',
        '4',
        '-trimpath',
        '-buildvcs=false',
        ...((recipe.buildTags ?? ['sqlite_fts5']).length
          ? ['-tags', (recipe.buildTags ?? ['sqlite_fts5']).join(',')]
          : []),
        '-ldflags',
        recipe.ldflags,
        '-o',
        output,
        recipe.module,
      ],
      stage,
    );
    const actual = requireArm64(output);
    if (actual.sha256 !== recipe.executableSha256) throw new Error('helper-build-not-reproducible:' + actual.sha256);
    const cache = path.join(tools, 'cache/helpers/' + helper, actual.sha256, recipe.target);
    ensureDirectory(cache);
    const destination = path.join(cache, recipe.binaryRelativePath);
    if (fs.existsSync(destination)) {
      if (fs.lstatSync(destination).isSymbolicLink() || requireArm64(destination).sha256 !== actual.sha256)
        throw new Error('helper-build-existing-artifact-differs');
    } else {
      fs.copyFileSync(output, destination, fs.constants.COPYFILE_EXCL);
    }
    return { file: destination, ...actual, sourceCommit: recipe.sourceCommit, patchSha256: recipe.patch.sha256 };
  } finally {
    const relative = path.relative(os.tmpdir(), workspace);
    if (!relative || relative.startsWith('..') || path.isAbsolute(relative))
      throw new Error('helper-build-unsafe-cleanup');
    fs.rmSync(workspace, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  }
}
module.exports = { buildHelper };
if (require.main === module) {
  const sourceIndex = process.argv.indexOf('--source');
  if (sourceIndex < 0 || !process.argv[sourceIndex + 1]) {
    console.error('Usage: node scripts/windows/helper-build.cjs --source <exact fork source>');
    process.exitCode = 1;
  } else {
    buildHelper(
      path.resolve(process.argv[sourceIndex + 1]),
      process.argv.includes('--helper') ? process.argv[process.argv.indexOf('--helper') + 1] : 'wacli',
    )
      .then((result) => console.log(JSON.stringify(result)))
      .catch((error) => {
        console.error(error.message);
        process.exitCode = 1;
      });
  }
}
