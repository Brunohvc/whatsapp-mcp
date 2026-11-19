# Vigia do zap da empresa -> Claude (19/11/2026). Mantem C:\Users\bruno\envio\vigia-zap\vigia.py rodando: se ele cair,
# sobe de novo em 30 s. Se outro vigia ja esta rodando (saida 3), encerra. Tarefa: "Pechinchao - vigia zap Claude".
. "$PSScriptRoot\comum.ps1"
Iniciar-Rotina 'vigia-zap-claude'
$vigia = 'C:\Users\bruno\envio\vigia-zap\vigia.py'
while ($true) {
    Log 'subindo vigia.py'
    $p = Start-Process -FilePath $script:PY -ArgumentList @('-B', ('"{0}"' -f $vigia)) -WorkingDirectory 'C:\Users\bruno\envio\vigia-zap' -NoNewWindow -Wait -PassThru
    if ($p.ExitCode -eq 3) { Log 'outro vigia ja esta rodando; encerro'; exit 0 }
    Log ("vigia.py saiu com codigo {0}; sobe de novo em 30 s" -f $p.ExitCode)
    Start-Sleep -Seconds 30
}
