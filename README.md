# slacrawl for Brief

Brief 1.110 connects to Slack through the Slack web app in a Brief-owned Chrome profile. To connect an account, open Settings in Brief and choose Slack. [Current setup guide](https://mmarco.github.io/brief/platform-setup.html)

This repository preserves the helper releases used by older versions of Brief. For those checkouts, consult the [public 1.102 helper lock](https://github.com/mmarco/brief/blob/804da98bd52f035ae81677506c9c61c11e779aab/slacrawl.lock.json). The commands below download and verify the historical releases.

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

| Platform | Source used by the historical package | Build records |
| --- | --- | --- |
| macOS | [Source tree](macos/source/) at `08151e63aff1fa496d1d1d15394377aae14c942d` | [Helper lock and release checksum](macos/provenance/) |
| Windows ARM64 | [Patched source tree](windows-arm64/source/) based on `c375da3b112c363926398d50ce485e506c829632` | [Base source manifest, patch and build lock](windows-arm64/provenance/) · [Rebuild instructions](windows-arm64/provenance/REPRODUCE-windows-arm64.md) |

Both source trees include the upstream MIT license. [macOS license](macos/source/LICENSE) · [Windows license](windows-arm64/source/LICENSE)
