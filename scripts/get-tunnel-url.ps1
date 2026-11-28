# Prints the trycloudflare.com address found in cloudflared's log, or nothing if it is not there yet.
param([string]$Log)
if (-not (Test-Path $Log)) { exit 0 }
try {
  $fs = [IO.File]::Open($Log, 'Open', 'Read', 'ReadWrite')
  $sr = New-Object IO.StreamReader($fs)
  $text = $sr.ReadToEnd()
  $sr.Close()
  $m = [regex]::Match($text, 'https://[a-z0-9-]+\.trycloudflare\.com')
  if ($m.Success) { $m.Value }
} catch { }
