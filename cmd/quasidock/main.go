package main

import (
	"fmt"
	"os"

	"github.com/quasidock/quasidock/internal/cli"
	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/win32"
)

func main() {
	if err := process.HardenSelf(false); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "quasidock:", err)
		win32.ExitProcess(process.MitigationStartupExitCode(err))
		return
	}
	code := cli.Run(os.Args[1:])
	win32.ExitProcess(code)
}
