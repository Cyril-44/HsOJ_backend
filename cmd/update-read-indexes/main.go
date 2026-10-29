package main

import (
	"context"
	"flag"
	"fmt"
	"hsoj/internal/platform/config"
	"hsoj/internal/store"
	"log"
	"os"
	"strings"
)

func main() {
	check := flag.Bool("check", false, "check index readiness with the API configuration, without changing the database")
	flag.Parse()
	if err := run(context.Background(), *check); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, check bool) error {
	dsn := strings.TrimSpace(os.Getenv("MAINTENANCE_DATABASE_URL"))
	if check {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		dsn = cfg.DatabaseURL
	} else if dsn == "" {
		return fmt.Errorf("set MAINTENANCE_DATABASE_URL to the target database using a table-owner maintenance account; API credentials are only used with --check")
	}
	db, err := store.Open(dsn)
	if err != nil {
		return fmt.Errorf("database unavailable")
	}
	defer db.DB.Close()
	if check {
		if err := store.CheckReadIndexes(ctx, db.DB); err != nil {
			return err
		}
		log.Print("read indexes verified; database unchanged")
		return nil
	}
	if err := store.ApplyReadIndexes(ctx, db.DB); err != nil {
		return err
	}
	log.Print("read indexes ready; business rows and history unchanged")
	return nil
}
