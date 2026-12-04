// Command gramdav stores file contents in Telegram storage channels and
// serves them over WebDAV. Run `gramdav help` for its subcommands.
package main

import (
	"context"
	"fmt"
	"os"

	"gramdav/internal/cli"
)

func main() {
	err := cli.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr)
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, "gramdav:", err)
	if cli.IsUsage(err) {
		os.Exit(2)
	}
	os.Exit(1)
}
