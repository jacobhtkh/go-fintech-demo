// Command go2ts generates TypeScript declarations from Go DTO structs.
//
// Usage:
//
//	go2ts -in ./internal/ledger/models.go,./internal/webhook/models.go -out ./client-demo/api.generated.ts
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jacobhtkh/go-fintech-demo/internal/go2ts"
)

func main() {
	in := flag.String("in", "", "comma-separated Go files to read (required)")
	out := flag.String("out", "", "TypeScript file to write (required)")
	flag.Parse()

	if *in == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "go2ts: both -in and -out are required")
		flag.Usage()
		os.Exit(2) // 2 = command-line usage error, by convention
	}
	if err := run(*in, *out); err != nil {
		slog.Error("go2ts failed", "err", err)
		os.Exit(1)
	}
}

// run parses the comma-separated input files and writes the rendered
// TypeScript to out, creating its directory if needed.
func run(in, out string) error {
	var paths []string
	for _, p := range strings.Split(in, ",") {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return fmt.Errorf("-in has no file paths: %q", in)
	}
	res, err := go2ts.ParseFiles(paths)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	if err := os.WriteFile(out, []byte(go2ts.Render(res)), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", out, err)
	}
	slog.Info("generated TypeScript", "out", out,
		"structs", len(res.Structs), "types", len(res.NamedTypes))
	return nil
}
