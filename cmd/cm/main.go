package main

import (
	"os"

	"github.com/mjabbur/libcm/internal/cmcli"
)

func main() {
	os.Exit(cmcli.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
