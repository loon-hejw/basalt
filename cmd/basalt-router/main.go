package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	listen := flag.String("listen", ":8080", "HTTP listen address")
	cellsFile := flag.String("cells", "", "Path to JSON file listing basalt cells")
	flag.Parse()

	var cfgs []CellConfig
	if *cellsFile != "" {
		raw, err := os.ReadFile(*cellsFile)
		if err != nil {
			log.Fatalf("read cells config: %v", err)
		}
		if err := json.Unmarshal(raw, &cfgs); err != nil {
			log.Fatalf("parse cells config: %v", err)
		}
	}
	router, err := NewFleetRouter(cfgs, nil)
	if err != nil {
		log.Fatalf("init fleet router: %v", err)
	}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           router.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("basalt-router listening on %s (%d cells)", *listen, len(cfgs))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
