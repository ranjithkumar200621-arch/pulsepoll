package main

import (
	"embed"
	"io/fs"
	"log"

	"pulsepoll/backend"
)

//go:embed frontend/dist
var frontend embed.FS

func main() {
	assets, err := fs.Sub(frontend, "frontend/dist")
	if err != nil {
		log.Fatal(err)
	}
	backend.Run(assets)
}
