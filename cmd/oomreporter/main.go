// Command oomreporter says which limit ran out when a container is killed for memory.
//
//	oomreporter agent       samples its node's cgroup counters and reports the kills they show
//	oomreporter controller  says on each pod what the reports say of it
//	oomreporter logreader   hands the agent the kernel log's kills, as numbers
//
// The agent reads no pod, the controller no node, and the log reader nothing of the API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	err := run(ctx, os.Args[1:], os.Getenv, rest.InClusterConfig, log)
	stop()
	if err != nil {
		log.Error("stopped", "error", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("want a mode: agent, controller or logreader")

// run runs the mode args name until ctx is done.
func run(ctx context.Context, args []string, env func(string) string, config func() (*rest.Config, error), log *slog.Logger) error {
	if len(args) == 0 {
		return errUsage
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() { usage(flags, flags.Output()) }
	var start func(context.Context, *rest.Config, *slog.Logger) error
	var offline func(context.Context, *slog.Logger) error
	switch args[0] {
	case "agent":
		start = agentFlags(flags, env)
	case "controller":
		start = controllerFlags(flags, env)
	case "logreader":
		offline = logReaderFlags(flags)
	default:
		return fmt.Errorf("%w, not %q", errUsage, args[0])
	}
	if err := flags.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		flags.SetOutput(os.Stderr)
		flags.Usage()
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if offline != nil {
		return offline(ctx, log)
	}
	cfg, err := config()
	if err != nil {
		return err
	}
	return start(ctx, cfg, log)
}

// alias is a flag's old name: it sets the flag, and the usage leaves it out.
type alias struct{ flag.Value }

// rename keeps old as an alias of the flag now called name.
// TODO(Q1472): drop the aliases once a release's chart has passed only the new names.
func rename(flags *flag.FlagSet, old, name string) {
	flags.Var(alias{flags.Lookup(name).Value}, old, "the old name of -"+name)
}

// usage writes the flags of flags to w, without their aliases.
func usage(flags *flag.FlagSet, w io.Writer) {
	shown := flag.NewFlagSet(flags.Name(), flag.ContinueOnError)
	shown.SetOutput(w)
	flags.VisitAll(func(f *flag.Flag) {
		if _, old := f.Value.(alias); !old {
			shown.Var(f.Value, f.Name, f.Usage)
			shown.Lookup(f.Name).DefValue = f.DefValue
		}
	})
	_, _ = fmt.Fprintf(w, "Usage of %s:\n", flags.Name())
	shown.PrintDefaults()
}
