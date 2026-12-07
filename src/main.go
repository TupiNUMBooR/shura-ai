package main

import (
	"log"
	"net/http"
	"time"
)

var version = "dev"

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	server := &http.Server{
		Addr:              ":8080",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("Starting shura-ai (version=%s) on %s", version, server.Addr)
	log.Fatal(server.ListenAndServe())
}
