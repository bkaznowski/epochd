// Command epochd changes the time that programs see. It is epochd's command line tool.
// Controller subcommands talk to a running epochd controller (EPOCHD_URL or --url).
// Injection subcommands directly patch a process via ptrace (Linux only).
//
// Usage:
//
//	epochd <command> [flags] [args]
//
// Controller subcommands, which also take --url=EPOCHD_URL:
//
//	create   --namespace=NS --selector=SEL --time=RFC3339 [--name=NAME] [--ttl=DURATION] [--freeze]
//	list
//	get      <id|name>
//	update   <id|name> --time=RFC3339 [--freeze]
//	advance  <id|name> --by=DURATION
//	delete   <id|name>
//	status   <id|name>
//	resolve  --namespace=NS --selector=SEL
//
// Local injection subcommands (Linux only, requires CAP_SYS_PTRACE or root):
//
//	inject   --pid=PID --time=RFC3339 [--freeze] [--debug]
//	reset    --pid=PID [--debug]
//	docker   set CONTAINER --time=RFC3339 [--freeze] [--watch] | reset CONTAINER
//	run      --time=RFC3339 [--freeze] [--track] [--mode=vdso|preload] [--quiet] [--debug] [--] COMMAND [ARGS]
//	scan     [--only=NAMES] [--at=DATE]... [--list] [--within=TIME] [--quick] [--verbose] [--json] [--junitxml=FILE] [--] COMMAND [ARGS]
//
// Diagnosis:
//
//	doctor   [--json] [--no-probe] [--preload-dir=DIR]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// stdout and stderr are package-level so tests can redirect them.
var (
	stdout io.Writer = os.Stdout
	stderr io.Writer = os.Stderr
)

// exitFunc ends the process with a command's exit status. It is a variable so tests
// can observe the status without terminating the test binary.
var exitFunc = os.Exit

func main() {
	err := run(os.Args[1:])
	if err == nil || errors.Is(err, flag.ErrHelp) { // -h has printed the help
		return
	}
	fmt.Fprintln(stderr, "epochd: "+err.Error())
	status := 1
	var start commandError
	if errors.As(err, &start) {
		status = start.status
	}
	os.Exit(status)
}

// commandError is a failure to start the command run was given, with the status a shell
// gives for it, so that a script can tell it from the command itself failing.
type commandError struct {
	error
	status int
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	switch args[0] {
	case "-h", "--help", "help":
		printUsage()
		return nil
	case "create":
		return cmdCreate(args[1:])
	case "list":
		return cmdList(args[1:])
	case "get":
		return cmdGet(args[1:])
	case "update":
		return cmdUpdate(args[1:])
	case "advance":
		return cmdAdvance(args[1:])
	case "delete":
		return cmdDelete(args[1:])
	case "status":
		return cmdStatus(args[1:])
	case "resolve":
		return cmdResolve(args[1:])
	case "inject":
		return cmdInject(args[1:])
	case "reset":
		return cmdReset(args[1:])
	case "run":
		return cmdRun(args[1:])
	case "scan":
		return cmdScan(args[1:])
	case "docker":
		return cmdDocker(args[1:])
	case "doctor":
		return cmdDoctor(args[1:])
	case "version", "--version", "-version":
		return cmdVersion(args[1:])
	default:
		return fmt.Errorf("unknown command %q\nRun 'epochd help' for usage", args[0])
	}
}

const usageText = `Usage: epochd <command> [flags]

Controller subcommands (require --url flag or EPOCHD_URL environment variable):
  create   --namespace=NS --selector=SEL --time=RFC3339 [--name=NAME] [--ttl=DURATION] [--freeze]
  list
  get      <id|name>
  update   <id|name> --time=RFC3339 [--freeze]
  advance  <id|name> --by=DURATION
  delete   <id|name>
  status   <id|name>
  resolve  --namespace=NS --selector=SEL

Local injection subcommands (Linux only, requires CAP_SYS_PTRACE or root):
  inject   --pid=PID --time=RFC3339 [--freeze] [--debug]
  reset    --pid=PID [--debug]
  docker   set CONTAINER --time=RFC3339 [--freeze] [--watch]
  docker   reset CONTAINER
           Changes the clock of a running Docker container or Compose service. --watch keeps running
           and covers processes the container starts later.
  run      --time=RFC3339 [--freeze] [--track] [--mode=vdso|preload] [--quiet] [--debug] [--] COMMAND [ARGS]
           --mode=vdso (default) uses ptrace and works on any binary, including Go and static ones.
           --mode=preload uses LD_PRELOAD: no ptrace or privileges, and children inherit the clock,
           but only for dynamically linked non-Go binaries.
           --debug traces the ptrace steps to stderr (the same as EPOCHD_PTRACE_DEBUG=1).
  scan     [--only=NAMES] [--at=DATE]... [--list] [--within=TIME] [--quick] [--verbose] [--json] [--junitxml=FILE] [--] COMMAND [ARGS]
           Runs a command, such as go test ./..., at dates that often break things (leap day, new
           year, clock changes, 2038...) and reports where it fails. Exits 1 if it fails at any.

Diagnosis:
  version
  doctor   [--json] [--no-probe] [--preload-dir=DIR]
           Checks whether this machine can fake the clock (kernel, ptrace_scope, capabilities,
           seccomp, security modules, the preload directory) and runs a short probe of each
           mode. Paste its output into a bug report. Exits 1 if a check failed.`

func printUsage() {
	fmt.Fprintln(stdout, usageText)
}
