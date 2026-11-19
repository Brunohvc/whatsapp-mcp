param([switch]$Iniciar)
$nome = 'Pechinchao - vigia zap Claude'
if ($Iniciar) { Start-ScheduledTask -TaskName $nome; Start-Sleep -Seconds 10 }
Get-ScheduledTask -TaskName $nome | % { '{0} | {1} | ultima: {2} res {3}' -f $_.TaskName, $_.State, (Get-ScheduledTaskInfo $_).LastRunTime, (Get-ScheduledTaskInfo $_).LastTaskResult }
Get-CimInstance Win32_Process -Filter "Name='python.exe'" | Where-Object { $_.CommandLine -match 'vigia\.py' } | % { 'python pid {0}: {1}' -f $_.ProcessId, $_.CommandLine }
'--- vigia.log'
Get-Content 'C:\Users\bruno\envio\vigia-zap\vigia.log' -Tail 15 -ErrorAction SilentlyContinue
'--- rotina log'
Get-Content ('C:\Users\bruno\envio\rotinas-script\vigia-zap-claude-{0}.log' -f (Get-Date -Format 'yyyy-MM-dd')) -Tail 5 -ErrorAction SilentlyContinue
