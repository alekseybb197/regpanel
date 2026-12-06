// Command regpanel — веб-панель и CLI для Docker Registry.
package main

import (
	"context"
	"os"

	"github.com/alekseybb197/regpanel/internal/cli"
)

func main() {
	os.Exit(cli.Run(context.Background(), os.Args[1:]))
}
