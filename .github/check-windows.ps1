# Запускает программу так, как это сделает человек, и проверяет автозапуск и правило экрана Windows.
param([string]$Program)
$ErrorActionPreference = "Stop"
$env:P2CALL_MEDIA_DIR = Join-Path $env:RUNNER_TEMP "media"
$env:P2CALL_MEDIA_TEST = "private"
$app = Start-Process -FilePath $Program -PassThru
$door = $null
foreach ($try in 1..50) {
  $file = Join-Path $env:P2CALL_MEDIA_DIR "panel.json"
  if (Test-Path $file) { $door = Get-Content $file | ConvertFrom-Json; break }
  Start-Sleep -Milliseconds 200
}
if (-not $door) { throw "панель не открылась" }
$head = @{ Authorization = "Bearer $($door.token)" }
function Ask($path, $body) { Invoke-RestMethod -Method Post -Uri "http://$($door.address)/api/$path" -Headers $head -Body ($body | ConvertTo-Json) }
$state = Ask "power" @{ on = $true }
if (-not $state.running) { throw "сервер не включился" }
$state = Ask "desk/autostart" @{ on = $true }
$key = "HKCU:\Software\Microsoft\Windows\CurrentVersion\Run"
if ((Get-ItemProperty $key)."P2Call Media" -notlike "*background*") { throw "нет автозапуска" }
Ask "desk/autostart" @{ on = $false } | Out-Null
if ((Get-ItemProperty $key).PSObject.Properties.Name -contains "P2Call Media") { throw "автозапуск не убрался" }
# Программа сама просит права и добавляет правило.
foreach ($try in 1..30) {
  $rule = Get-NetFirewallRule -DisplayName "P2Call Media" -ErrorAction SilentlyContinue
  if ($rule) { break }
  Start-Sleep -Milliseconds 500
}
if (-not $rule) { throw "нет правила экрана" }
$link = $state.links[0].link
$login = ($link -replace "^turn:", "") -replace "@.*$", ""
go run ./tests/load -login $login -mbit 10 -for 5s
if ($LASTEXITCODE) { throw "стрим не прошёл" }
Ask "desk/quit" @{} | Out-Null
if (-not $app.WaitForExit(10000)) { throw "программа не закрылась" }
Write-Host "Windows: всё работает"
