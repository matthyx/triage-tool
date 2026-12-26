package main

import (
	"context"
	"fmt"
	"os"

	"github.com/joho/godotenv"
)

func main() {
	_ = godotenv.Load()
	if len(os.Args) > 1 && os.Args[1] == "stats" {
		if err := runStatsCommand(context.Background(), os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "stats failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		fmt.Println("GITHUB_TOKEN env var is required for GraphQL API")
		os.Exit(1)
	}

	var store Store = noopStore{}
	var ghClient GHClient = NewRealGHClient(token)

	dbPath, disabled, explicit := resolveStorePath("")
	if !disabled {
		sqlStore, err := OpenStore(dbPath)
		if err != nil {
			if explicit {
				fmt.Fprintf(os.Stderr, "error opening sqlite store %s: %v\n", dbPath, err)
				os.Exit(1)
			}
			fmt.Fprintf(os.Stderr, "warning: disabling sqlite store %s: %v\n", dbPath, err)
		} else {
			defer func() { _ = sqlStore.Close() }()
			store = sqlStore
			ghClient = NewCachedGHClient(ghClient, sqlStore)
		}
	}

	RunWithStore(context.Background(), ghClient, NewRealMulticaClient(), store)
}
