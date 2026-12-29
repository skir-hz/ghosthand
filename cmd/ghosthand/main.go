package main

import (
	"fmt"
	"os"

	"github.com/skir-hz/ghosthand/internal/version"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-V" || os.Args[1] == "--version") {
		fmt.Printf("ghosthand %s\n", version.Version)
		return
	}
	fmt.Fprintf(os.Stderr, "ghosthand %s (Go rewrite skeleton; M0 not yet implemented)\n", version.Version)
	os.Exit(2)
}
