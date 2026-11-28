# Appends the three random secrets that `make init` adds to .env. Writes plain LF text, no BOM.
$ErrorActionPreference = 'Stop'
function RandHex([int]$n) {
  $b = New-Object byte[] $n
  $rng = [Security.Cryptography.RandomNumberGenerator]::Create()
  $rng.GetBytes($b)
  -join ($b | ForEach-Object { $_.ToString('x2') })
}
$text = "INTERNAL_API_TOKEN=$(RandHex 24)`nJWT_SECRET=$(RandHex 32)`nOTP_PEPPER=$(RandHex 32)`n"
$path = Join-Path (Get-Location) '.env'
[IO.File]::AppendAllText($path, $text, (New-Object Text.UTF8Encoding($false)))
