// Lançador do vigia. O launchd roda este binário, e o macOS cobra a permissão de pasta (Acesso Total
// ao Disco) dele, não do python3 do sistema inteiro. Ele só sobe o vigia.py como filho, repassa o
// SIGTERM e devolve o código de saída. Os filhos (python, claude) herdam a permissão dele.
package main

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	dir := filepath.Dir(filepath.Dir(exe)) // bin/vigia-claude -> vigia-claude/
	cmd := exec.Command("/usr/bin/python3", "-u", filepath.Join(dir, "vigia.py"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		panic(err)
	}
	sinais := make(chan os.Signal, 1)
	signal.Notify(sinais, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for s := range sinais {
			cmd.Process.Signal(s)
		}
	}()
	if err := cmd.Wait(); err != nil {
		if saida, ok := err.(*exec.ExitError); ok {
			os.Exit(saida.ExitCode())
		}
		os.Exit(1)
	}
}
