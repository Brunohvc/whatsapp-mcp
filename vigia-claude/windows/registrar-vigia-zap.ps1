# Registra a tarefa "Pechinchao - vigia zap Claude" (19/11/2026): sobe no logon do bruno e e conferida a cada 10 min
# (IgnoreNew: se ja esta rodando, nada acontece), sem limite de tempo. O nome nao comeca com "Pechinchao - rotina" de
# proposito: o reinicio das 23h espera as rotinas terminarem e esta nunca termina. Desfazer:
#   Unregister-ScheduledTask -TaskName 'Pechinchao - vigia zap Claude' -Confirm:$false
$ErrorActionPreference = 'Stop'
$pasta = 'C:\Users\bruno\envio\rotinas-script'
$nome = 'Pechinchao - vigia zap Claude'
$usuario = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$acao = New-ScheduledTaskAction -Execute 'wscript.exe' -Argument ('"{0}" vigia-zap-claude.ps1' -f (Join-Path $pasta 'rodar-oculto.vbs'))
$logon = New-ScheduledTaskTrigger -AtLogOn -User $usuario
$conferir = New-ScheduledTaskTrigger -Once -At (Get-Date).Date -RepetitionInterval (New-TimeSpan -Minutes 10) -RepetitionDuration (New-TimeSpan -Days 3650)
$cfg = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew `
    -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable
$pr = New-ScheduledTaskPrincipal -UserId $usuario -LogonType Interactive -RunLevel Limited
Unregister-ScheduledTask -TaskName $nome -Confirm:$false -ErrorAction SilentlyContinue
Register-ScheduledTask -TaskName $nome -Action $acao -Trigger @($logon, $conferir) -Settings $cfg -Principal $pr `
    -Description 'Mensagem do zap pessoal do Bruno para o zap da empresa vira pedido ao Claude deste notebook. Ver C:\Users\bruno\envio\vigia-zap\vigia.py.' | Out-Null
"registrada: $nome"
Get-ScheduledTask -TaskName $nome | % { "{0} | {1} | prox: {2}" -f $_.TaskName, $_.State, (Get-ScheduledTaskInfo $_).NextRunTime }
