package main

import (
	"os"

	"github.com/jdeepd/arcxp-media/cmd"
)

func main() {
	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}
