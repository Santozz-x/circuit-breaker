// Comando cbctl: utilitarios de operacao do Circuit Breaker.
package main

import (
	"fmt"
	"os"

	"circuitbreaker/internal/gateway"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "token" && os.Args[2] == "new" {
		token, hash, err := gateway.GenerateToken()
		if err != nil {
			fmt.Fprintln(os.Stderr, "erro:", err)
			os.Exit(1)
		}
		// O token vai para stdout (copie para o agente); o hash e a linha do cadastro.
		fmt.Println("token (entregue ao agente, nao guarde em arquivo versionado):")
		fmt.Println(token)
		fmt.Println()
		fmt.Println("linha para config/agents.yaml:")
		fmt.Printf("    token_sha256: %q\n", hash)
		return
	}
	fmt.Fprintln(os.Stderr, "uso: cbctl token new")
	os.Exit(2)
}
