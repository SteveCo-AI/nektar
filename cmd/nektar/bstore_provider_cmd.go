package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

func cmdBstoreProvider(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		fmt.Println("usage: nektar hub bstore-provider <init -data <DIR> | run -config <provider.json>>")
		return nil
	}
	sub := ""
	var subArgs []string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		subArgs = args[1:]
	} else {
		sub = "run"
		subArgs = args
	}

	switch sub {
	case "init":
		fs := flag.NewFlagSet("bstore-provider init", flag.ContinueOnError)
		dataDir := fs.String("data", "", "Provider data directory")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		if strings.TrimSpace(*dataDir) == "" {
			return errors.New("usage: nektar hub bstore-provider init -data <DIR>")
		}
		pubHex, err := initBstoreProviderData(strings.TrimSpace(*dataDir))
		if err != nil {
			return err
		}
		fmt.Println(pubHex)
		return nil
	case "run":
		fs := flag.NewFlagSet("bstore-provider run", flag.ExitOnError)
		cfgPath := fs.String("config", os.Getenv("NEKTAR_BSTORE_PROVIDER_CONFIG"), "Path to bstore-provider JSON config")
		_ = fs.Parse(subArgs)
		if strings.TrimSpace(*cfgPath) == "" {
			return errors.New("usage: nektar hub bstore-provider run -config <provider.json>")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runBstoreProvider(ctx, strings.TrimSpace(*cfgPath))
	case "help", "-h", "--help":
		fmt.Println(`nektar hub bstore-provider — LightBSV BRC-178 bstore storage provider

Usage:
  nektar hub bstore-provider init -data <DIR>            Initialize provider wallet & print 66-hex identity key
  nektar hub bstore-provider run  -config <provider.json> Run BRC-178 /bstore/v1/{challenge,renew,settle,terms} + BRC-167 /chirp/v1/objects/{hash}`)
		return nil
	default:
		return fmt.Errorf("unknown bstore-provider subcommand %q (expected: init | run)", sub)
	}
}
