#!/usr/bin/env python3
"""Vigia do zap da empresa -> Claude Code.

Mensagem que chega no WhatsApp da empresa vinda do zap pessoal do Bruno vira pedido para o
Claude Code deste Mac (claude -p, sempre na mesma sessao); a resposta final volta pelo mesmo chat.
Quando o Bruno pede para executar em outro notebook, o Claude do Mac repassa com remoto.py.

Roda como servico launchd com.brunohenrique.whatsapp-vigia-claude (log em vigia.log).
"/nova" no zap comeca outra conversa. Desde 16/11/2026 ele tambem comeca outra sozinho na primeira mensagem do dia
ou quando o contexto da conversa passa de LIMITE_CONTEXTO (cada mensagem rele a conversa inteira; sessao longa
gasta muito do limite). Assim que pega as mensagens, marca como lidas (tique azul).
"""
import contextlib
import glob
import json
import logging
import os
import sqlite3
import subprocess
import time
import urllib.error
import urllib.request
import uuid

AQUI = os.path.dirname(os.path.abspath(__file__))
BANCO = os.path.expanduser("~/whatsapp-mcp/contas/trabalho/store/messages.db")
PONTE = "http://127.0.0.1:8742/api"
CHATS = ("35197424775205@lid", "554797040601@s.whatsapp.net")  # zap pessoal do Bruno, por LID e por numero
DESTINO = "554797040601"
CLAUDE = os.path.expanduser("~/.local/bin/claude")
PASTA = os.path.expanduser("~/Documents/grupos-pechinchao")
MODELO = "opus"
INTERVALO = 3  # segundos entre consultas ao banco
TEMPO_MAX = 30 * 60  # segundos por pedido
CONTEXTO = 6  # mensagens anteriores do chat que vao junto, para ele poder responder a um relatorio
ESTADO = os.path.join(AQUI, "estado.json")
INSTRUCOES = os.path.join(AQUI, "instrucoes.md")
NOVA = {"/nova", "/novo", "nova conversa"}
LIMITE_CONTEXTO = 250_000  # tokens de contexto da ultima resposta; acima disso a proxima mensagem abre conversa nova
PROJETOS = os.path.expanduser("~/.claude/projects")

log = logging.getLogger("vigia")


def chamar_ponte(rota, corpo, tempo=60):
    req = urllib.request.Request(
        f"{PONTE}/{rota}",
        data=json.dumps(corpo).encode(),
        headers={"Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=tempo) as r:
            return json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        return {"success": False, "message": f"HTTP {e.code}: {e.read()[:300]!r}"}
    except Exception as e:  # ponte fora do ar
        return {"success": False, "message": str(e)}


def enviar(texto):
    """Manda texto para o zap pessoal do Bruno pelo zap da empresa, em partes se for enorme."""
    texto = texto.strip() or "(resposta vazia)"
    partes = [texto[i : i + 60000] for i in range(0, len(texto), 60000)]
    ok = True
    for p in partes:
        r = chamar_ponte("send", {"recipient": DESTINO, "message": p})
        if not r.get("success"):
            ok = False
            log.error("falha ao enviar: %s", r.get("message"))
    return ok


def carregar_estado():
    try:
        with open(ESTADO) as f:
            return json.load(f)
    except FileNotFoundError:
        # primeira vez: comeca do fim do banco, sem responder o que ja estava la
        with abrir_banco() as db:
            fim = db.execute("select coalesce(max(rowid), 0) from messages").fetchone()[0]
        return {"ultimo_rowid": fim, "vistos": [], "sessao": None}


def salvar_estado(estado):
    estado["vistos"] = estado["vistos"][-500:]
    tmp = ESTADO + ".tmp"
    with open(tmp, "w") as f:
        json.dump(estado, f, indent=1)
    os.replace(tmp, ESTADO)


def abrir_banco():
    """Conexao so de leitura, fechada ao sair do with (o with do sqlite3 sozinho nao fecha)."""
    db = sqlite3.connect(f"file:{BANCO}?mode=ro", uri=True, timeout=10)
    db.row_factory = sqlite3.Row
    return contextlib.closing(db)


def novas_mensagens(estado):
    marcas = ",".join("?" * len(CHATS))
    with abrir_banco() as db:
        fim = db.execute("select coalesce(max(rowid), 0) from messages").fetchone()[0]
        linhas = db.execute(
            f"select rowid, * from messages where rowid > ? and rowid <= ? "
            f"and chat_jid in ({marcas}) and is_from_me = 0 order by rowid",
            (estado["ultimo_rowid"], fim, *CHATS),
        ).fetchall()
        msgs = [dict(m) for m in linhas if m["id"] not in estado["vistos"]]
        anteriores = []
        if msgs:
            anteriores = db.execute(
                f"select * from messages where chat_jid in ({marcas}) and rowid <= ? "
                f"and id not in ({','.join('?' * len(msgs))}) order by timestamp desc limit ?",
                (*CHATS, fim, *[m["id"] for m in msgs], CONTEXTO),
            ).fetchall()
    estado["ultimo_rowid"] = fim
    return msgs, [dict(m) for m in reversed(anteriores)]


def descrever(m, baixar):
    texto = (m.get("content") or "").strip()
    tipo = m.get("media_type")
    if tipo:
        anexo = f"[{tipo}]"
        if baixar:
            r = chamar_ponte("download", {"message_id": m["id"], "chat_jid": m["chat_jid"]}, tempo=120)
            if r.get("success") and r.get("path"):
                anexo = f"[{tipo} salvo em {r['path']}]"
            else:
                anexo = f"[{tipo}; nao consegui baixar: {r.get('message')}]"
        texto = f"{anexo} {texto}".strip()
    return texto


def montar_pedido(msgs, anteriores):
    linhas = []
    if anteriores:
        linhas.append("Ultimas mensagens do chat, so como contexto:")
        for m in anteriores:
            quem = "Zap da empresa -> Bruno" if m["is_from_me"] else "Bruno"
            texto = descrever(m, baixar=False)
            if len(texto) > 400:
                texto = texto[:400] + "..."
            linhas.append(f"[{m['timestamp'][5:16]}] {quem}: {texto}")
        linhas.append("")
        linhas.append("Mensagem nova do Bruno:" if len(msgs) == 1 else "Mensagens novas do Bruno:")
    for m in msgs:
        linhas.append(f"[{m['timestamp'][5:16]}] {descrever(m, baixar=True)}")
    return "\n".join(linhas)


def contexto_da_sessao(sessao):
    """Tokens de contexto da ultima resposta da sessao, lidos do fim do transcript (0 se nao achar)."""
    for arq in glob.glob(os.path.join(PROJETOS, "*", f"{sessao}.jsonl")):
        with open(arq, "rb") as f:
            f.seek(0, 2)
            f.seek(max(0, f.tell() - 400_000))
            linhas = f.read().decode("utf-8", "replace").splitlines()
        for linha in reversed(linhas):
            if '"usage"' not in linha:
                continue
            try:
                u = json.loads(linha)["message"]["usage"]
            except (ValueError, KeyError, TypeError):
                continue
            return (u.get("input_tokens", 0) + u.get("cache_read_input_tokens", 0)
                    + u.get("cache_creation_input_tokens", 0))
    return 0


def girar_sessao(estado):
    """Conversa nova automatica: primeira mensagem do dia ou contexto acima do limite."""
    hoje = time.strftime("%Y-%m-%d")
    if estado.get("sessao"):
        ctx = contexto_da_sessao(estado["sessao"])
        if estado.get("sessao_dia") != hoje or ctx > LIMITE_CONTEXTO:
            log.info("conversa nova automatica (sessao de %s, contexto %d tokens)", estado.get("sessao_dia"), ctx)
            estado["sessao"] = None
    if not estado.get("sessao"):
        estado["sessao_dia"] = hoje
    salvar_estado(estado)


def perguntar_ao_claude(pedido, estado):
    base = [
        CLAUDE, "-p",
        "--output-format", "json",
        "--permission-mode", "auto",
        "--model", MODELO,
        "--append-system-prompt-file", INSTRUCOES,
    ]
    for tentativa in (1, 2):
        sessao = estado.get("sessao")
        if sessao:
            cmd = base + ["--resume", sessao]
        else:
            sessao = str(uuid.uuid4())
            cmd = base + ["--session-id", sessao]
        log.info("claude %s (sessao %s)", "resume" if estado.get("sessao") else "nova", sessao)
        try:
            r = subprocess.run(
                cmd, input=pedido, capture_output=True, text=True, encoding="utf-8",
                cwd=PASTA, timeout=TEMPO_MAX,
            )
        except subprocess.TimeoutExpired:
            return f"⚠️ O Claude passou de {TEMPO_MAX // 60} min nesse pedido e eu parei."
        saida = None
        for linha in reversed(r.stdout.strip().splitlines()):
            try:
                saida = json.loads(linha)
                break
            except ValueError:
                continue
        if saida and saida.get("session_id"):
            estado["sessao"] = saida["session_id"]
            salvar_estado(estado)
        if saida and not saida.get("is_error") and saida.get("result") is not None:
            return saida["result"]
        erro = (saida or {}).get("result") or r.stderr.strip() or r.stdout.strip() or f"saida {r.returncode}"
        log.error("claude falhou (tentativa %d): %s", tentativa, erro[:1000])
        if tentativa == 1 and estado.get("sessao") and "conversation" in erro.lower():
            estado["sessao"] = None  # sessao sumiu: comeca outra e tenta de novo
            continue
        return f"⚠️ Deu erro no Claude: {erro[:800]}"
    return "⚠️ Deu erro no Claude."


def tratar(msgs, anteriores, estado):
    estado["vistos"] += [m["id"] for m in msgs]
    salvar_estado(estado)  # antes de rodar: se o vigia cair no meio, o pedido nao roda duas vezes
    for chat in {m["chat_jid"] for m in msgs}:
        ids = [m["id"] for m in msgs if m["chat_jid"] == chat]
        r = chamar_ponte("read", {"chat_jid": chat, "message_ids": ids})
        if not r.get("success"):
            log.warning("nao marcou como lida: %s", r.get("message"))

    resto = [m for m in msgs if (m.get("content") or "").strip().lower() not in NOVA]
    if len(resto) < len(msgs):
        estado["sessao"] = None
        salvar_estado(estado)
        log.info("conversa nova a pedido")
        if not resto:
            enviar("Conversa nova. Pode mandar.")
            return
        anteriores = []

    girar_sessao(estado)
    pedido = montar_pedido(resto, anteriores)
    log.info("pedido: %s", pedido[-500:].replace("\n", " | "))
    inicio = time.time()
    resposta = perguntar_ao_claude(pedido, estado)
    log.info("resposta em %.0fs: %s", time.time() - inicio, resposta[:300].replace("\n", " | "))
    enviar(resposta)


def main():
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    estado = carregar_estado()
    salvar_estado(estado)
    log.info("vigia de pe a partir do rowid %s", estado["ultimo_rowid"])
    try:  # ~/Documents e protegido pelo macOS: avisa logo se o servico nao enxerga a pasta
        os.listdir(PASTA)
    except OSError as e:
        log.error("sem acesso a %s: %s", PASTA, e)
    while True:
        try:
            antes = estado["ultimo_rowid"]
            msgs, anteriores = novas_mensagens(estado)
            if msgs:
                tratar(msgs, anteriores, estado)
            elif estado["ultimo_rowid"] != antes:
                salvar_estado(estado)
        except Exception:
            log.exception("erro no laco")
        time.sleep(INTERVALO)


if __name__ == "__main__":
    main()
