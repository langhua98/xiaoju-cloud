# 更换主密钥：生成一把新主密钥，把数据库里用旧主密钥加密的全部改用新的，然后丢掉旧主密钥。
# 换完以后，之前的数据库备份（Telegram 置顶的、网盘「数据库备份」文件夹里的、本机 backups\ 里的）都解不开了，
# 「彻底删除」过的文件留在这些旧备份里的密钥也就跟着作废。
#   rotate-key.ps1
# 会重启云盘两次（打断正在进行的上传），挑没人用的时候。
param([string]$Root = 'C:\xiaoju')
. "$PSScriptRoot\common.ps1"
Assert-Admin

$envs = Read-EnvFile $EnvFile
$old = $envs['XIAOJU_MASTER_KEY']
if (-not $old) { throw "$EnvFile 里没有 XIAOJU_MASTER_KEY。" }
if ($envs['XIAOJU_PREVIOUS_MASTER_KEY']) {
    throw "$EnvFile 里已经有 XIAOJU_PREVIOUS_MASTER_KEY（上次没换完？）。先看日志，确认云盘能正常启动后删掉那一行再来。"
}

$new = New-Secret 32
Write-Host ''
Write-Host '新的主密钥（先另外存好，比如密码管理器；丢了所有文件都解不开）：' -ForegroundColor Yellow
Write-Host $new
Write-Host ''
$ok = Read-Host '存好了输入 yes 继续'
if ($ok -ne 'yes') { Write-Host '没有改动。'; return }

# 换完之前旧主密钥还要用，留一份；成功以后删掉
$keep = "$EnvFile.before-rotate"
Copy-Item -Force $EnvFile $keep

Step '用新主密钥重新加密（云盘启动时做）'
$envs['XIAOJU_PREVIOUS_MASTER_KEY'] = $old
$envs['XIAOJU_MASTER_KEY'] = $new
Write-EnvFile $EnvFile $envs
Stop-Xiaoju
Start-Xiaoju
$up = $false
foreach ($i in 1..90) {
    Start-Sleep -Seconds 2
    if (Test-Health) { $up = $true; break }
}
if (-not $up) {
    Write-Warning "三分钟了云盘还没起来，看看日志：$Logs"
    Write-Warning "$EnvFile 里新旧两把主密钥都留着（旧的也在 $keep），查清楚之前不要删。"
    exit 1
}

Step '丢掉旧主密钥'
$envs.Remove('XIAOJU_PREVIOUS_MASTER_KEY')
Write-EnvFile $EnvFile $envs
Remove-Item -Force $keep
Stop-Xiaoju
Start-Xiaoju
foreach ($i in 1..30) {
    Start-Sleep -Seconds 2
    if (Test-Health) { break }
}

Step '本机备份一次（新主密钥）'
& "$PSScriptRoot\backup.ps1" -Root $Root

Write-Host ''
Write-Host '主密钥换好了。云盘已经在后台往 Telegram 发新的加密备份。' -ForegroundColor Green
Write-Host '还要做：'
Write-Host "  1. GitHub 仓库 Settings → Secrets → Actions 里的 XIAOJU_MASTER_KEY 改成新的，再跑一次「Deploy to Hugging Face Space」（中转站也用这把密钥）。"
Write-Host "  2. $Backups 里更早的 .dump 用的是旧密钥，恢复出来的文件打不开，可以删掉（14 天后也会自动删）。"
Write-Host '  3. 别处另外存过的旧主密钥也删掉。'
