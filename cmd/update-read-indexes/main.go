package main

import (
	"context"
	"hsoj/internal/platform/config"
	"hsoj/internal/store"
	"log"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		log.Fatal("database unavailable")
	}
	defer db.DB.Close()
	if err := store.ApplyReadIndexes(context.Background(), db.DB); err != nil {
		log.Fatal(err)
	}
	log.Print("read indexes ready; business rows and history unchanged")
}
