package main

import (
	"encoding/json"
	"log"
	"os"

	"github.com/rewindly-dev/rewindly-go/example/config"
	"github.com/rewindly-dev/rewindly-go/example/internal/infrastructure/repository"
)

func main() {
	settings, err := config.NewConfig()
	if err != nil {
		log.Fatal(err)
	}

	database, err := repository.OpenDatabase(settings.MySQL.ToConfig())
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			log.Printf("close database: %v", err)
		}
	}()

	posts, err := repository.NewPostRepository(database).FindAll()
	if err != nil {
		log.Fatal(err)
	}

	if err := json.NewEncoder(os.Stdout).Encode(posts); err != nil {
		log.Fatal(err)
	}
}
