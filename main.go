// bubble runs commands in a Bubblewrap sandbox.
package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "__supervise":
			return supervise()
		case "__session":
			return sessionLoop(args[1:])
		case "__client":
			return sessionClient(args[1:])
		case "__exec":
			return execCommand(args[1:])
		}
	}
	status, err := dispatch(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bubble: "+err.Error())
	}
	return status
}

func dispatch(args []string) (int, error) {
	if insideSandbox() {
		return 1, errors.New("bubble only runs on the host, outside the sandbox")
	}
	if len(args) > 0 && slices.Contains([]string{"grants", "ls", "attach", "stop"}, args[0]) {
		cfg, err := loadConfig()
		if err != nil {
			return 1, err
		}
		switch command, rest := args[0], args[1:]; {
		case command == "grants" && len(rest) == 0:
			return editGrants(cfg)
		case command == "ls" && len(rest) == 0:
			return failed(printSessions(cfg))
		case command == "attach" && len(rest) <= 1:
			return attachSession(cfg, strings.Join(rest, ""))
		case command == "stop" && len(rest) == 1:
			return failed(stopSession(cfg, rest[0]))
		}
		return 2, errors.New("unexpected arguments; see bubble --help")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return 1, err
	}
	cli, err := parseCommandLine(args, cwd)
	if err != nil {
		return 2, err
	}
	if cli.help {
		printUsage(os.Stdout)
		return 0, nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return 1, err
	}
	grants, err := loadGrants(cwd)
	if err != nil {
		return 1, err
	}
	p, err := newPlan(cfg, cwd, merge(grants, cli))
	if err != nil {
		return 1, err
	}
	if cli.dryRun {
		defer p.close()
		return failed(p.explain(os.Stdout))
	}
	return p.run()
}

func failed(err error) (int, error) {
	if err != nil {
		return 1, err
	}
	return 0, nil
}
