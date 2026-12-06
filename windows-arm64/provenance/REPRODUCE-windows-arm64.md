# Reproduce the native Windows ARM64 executable

Use native Windows ARM64 PowerShell, Git and the exact Go/compiler archives and executable hashes in windows-helper-toolchain.lock.json. These steps reproduce the executable, not ZIP container metadata. No real account/store or provider operation is required.

The attached CJS files are exact Brief-side validation/build references; running them requires the full Brief native worktree, esbuild and the owned process host. The direct Go recipe below uses the same reviewed source, patch, flags and toolchain.

```powershell
$here = $PWD.Path
$recipe = Get-Content './slacrawl.build.lock.json' -Raw | ConvertFrom-Json
$tools = Join-Path $env:USERPROFILE '.local/share/brief-dev'
$go = Join-Path $tools $recipe.goRelativePath
gh repo clone mmarco/slacrawl source -- --no-checkout
git -c core.autocrlf=false -C source checkout --detach c375da3b112c363926398d50ce485e506c829632
git -c core.autocrlf=false -C source apply --whitespace=error-all (Join-Path $here 'slacrawl-win32-arm64.patch')
if ($LASTEXITCODE -ne 0) { throw 'Source/patch mismatch' }
$env:GOOS = 'windows'
$env:GOARCH = 'arm64'
$env:GOARM64 = 'v8.0'
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-mod=readonly'
$env:GOWORK = 'off'
$env:GOENV = 'off'
$env:GOTOOLCHAIN = 'local'
$env:GOTELEMETRY = 'off'
$env:GOMAXPROCS = '4'
Push-Location source
try {
  $buildArgs = @('build','-p','4','-trimpath','-buildvcs=false')
  $tags = @()
  if ($tags.Count) { $buildArgs += @('-tags', ($tags -join ',')) }
  $output = Join-Path $here $recipe.binaryRelativePath
  $buildArgs += @('-ldflags', $recipe.ldflags, '-o', $output, $recipe.module)
  & $go @buildArgs
  if ($LASTEXITCODE -ne 0) { throw 'Native Go build failed' }
  if ((Get-FileHash -LiteralPath $output -Algorithm SHA256).Hash.ToLowerInvariant() -ne $recipe.executableSha256) { throw 'Reproduction hash mismatch' }
} finally { Pop-Location }
```

The release tag points to the base commit; the exact attached patch is required. Source manifests record every base Git blob and each patched-file blob. Both controlled native Brief builds produced the pinned executable hash. Mac binaries and assets are separate and unchanged.
