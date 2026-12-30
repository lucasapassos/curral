package main

import (
	"errors"
	"flag"
	"fmt"

	"github.com/lucasapassos/curral/internal/scaffold"
)

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	profile := fs.String("profile", "standalone", "standalone, gateway, worker or kubernetes")
	dir := fs.String("dir", ".", "directory for the new configuration")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("init takes no positional arguments")
	}
	if err := scaffold.Init(*dir, *profile); err != nil {
		return err
	}
	fmt.Printf("Created %s configuration in %q.\n", *profile, *dir)
	if *profile != "worker" {
		fmt.Println("Store the reader password from .credentials/reader.password securely, then remove the file.")
	}
	switch *profile {
	case "standalone":
		fmt.Println("From that directory, run curral serve --config curral.yaml and try SELECT * FROM orders.")
	case "gateway", "worker":
		fmt.Println("Provide the TLS files named in curral.yaml and the immutable snapshot in catalog.yaml. Copy the gateway users.yaml to the worker before starting either node.")
	case "kubernetes":
		fmt.Println("Add config/ca.pem and create Secret curral-config from config/ only. Provision chart TLS Secrets, images, audit storage and the curral-snapshot PVC before installing with -f values.yaml.")
	}
	return nil
}
