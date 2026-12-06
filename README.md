# slacrawl for Brief

This repository contains the version of the Slack CLI that [Brief](https://github.com/mmarco/brief) uses. The [Brief helper lock](https://github.com/mmarco/brief/blob/main/slacrawl.lock.json) pins a separate release for each platform. From a Brief checkout, run `npm run install:slacrawl` to download and verify the helper automatically. For a manual download, use the commands for your platform in an empty directory. Both releases are public.

## macOS

Download the universal binary archive and its checksum from [brief-v0.2.9](https://github.com/mmarco/brief-slacrawl/releases/tag/brief-v0.2.9). Continue when `shasum` reports `OK` for the archive.

```sh
release='https://github.com/mmarco/brief-slacrawl/releases/download/brief-v0.2.9'
archive='slacrawl_0.2.9-brief_universal_darwin_all.tar.gz'
curl -fL -o "$archive" "$release/$archive" &&
  curl -fL -o checksums.txt "$release/checksums.txt" &&
  shasum -a 256 -c checksums.txt
```

## Windows ARM64

Use PowerShell to download the files from [brief-v0.2.6-windows-arm64-0dc27f48](https://github.com/mmarco/brief-slacrawl/releases/tag/brief-v0.2.6-windows-arm64-0dc27f48) and check each one against `SHA256SUMS`. The ZIP contains the Windows binary. The release also includes the original build record, `checksums-windows-arm64.txt`.

```powershell
$release = 'https://github.com/mmarco/brief-slacrawl/releases/download/brief-v0.2.6-windows-arm64-0dc27f48'
$files = @(
    'slacrawl_0.2.6-brief_windows_arm64_0dc27f48.zip'
    'checksums-windows-arm64.txt'
)
Invoke-WebRequest -UseBasicParsing "$release/SHA256SUMS" -OutFile SHA256SUMS -ErrorAction Stop
$manifest = Get-Content -LiteralPath SHA256SUMS -ErrorAction Stop
foreach ($file in $files) {
    Invoke-WebRequest -UseBasicParsing "$release/$file" -OutFile $file -ErrorAction Stop
    $hash = (Get-FileHash -LiteralPath $file -Algorithm SHA256 -ErrorAction Stop).Hash
    if ($manifest -notcontains "$hash  $file") { throw "Checksum mismatch for $file" }
    Write-Output "Verified $file"
}
```

## Source and build records

| Platform | Source used by Brief | Build records |
| --- | --- | --- |
| macOS | [Source tree](macos/source/) at `08151e63aff1fa496d1d1d15394377aae14c942d` | [Helper lock and release checksum](macos/provenance/) |
| Windows ARM64 | [Patched source tree](windows-arm64/source/) based on `c375da3b112c363926398d50ce485e506c829632` | [Base source manifest, patch and build lock](windows-arm64/provenance/) · [Rebuild instructions](windows-arm64/provenance/REPRODUCE-windows-arm64.md) |

Both source trees include the upstream MIT license. [macOS license](macos/source/LICENSE) · [Windows license](windows-arm64/source/LICENSE)
