package main

import (
	"os"

	"bdpan/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:]))
}
