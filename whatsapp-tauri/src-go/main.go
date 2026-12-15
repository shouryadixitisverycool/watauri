package main

import (
	"log"
	"net/http"
	"time"
)

var (
	wa       *WAManager
	store    *UserDataStore
	eventBus = newEventBus()
)

func main() {
	log.Println("[main] Starting WhatsApp Tauri backend...")

	var err error

	log.Println("[main] Initializing user data store...")
	store, err = newUserDataStore()
	if err != nil {
		log.Fatalf("[main] Failed to open userdata.db: %v", err)
	}
	log.Println("[main] User data store ready")

	log.Println("[main] Initializing WhatsApp manager...")
	wa, err = newWAManager(store)
	if err != nil {
		log.Fatalf("[main] Failed to create WAManager: %v", err)
	}
	log.Printf("[main] WhatsApp manager ready (status: %s)", wa.GetStatus())
	go warmBootstrapCache()

	http.HandleFunc("/health", withCORS(handleHealth))
	http.HandleFunc("/api/bootstrap", withCORS(handleBootstrap))
	http.HandleFunc("/api/events", withCORS(handleEvents))
	http.HandleFunc("/api/chats", withCORS(handleChats))
	http.HandleFunc("/api/chats/", withCORS(handleMessages))
	http.HandleFunc("/api/profile", withCORS(handleProfile))
	http.HandleFunc("/api/auth/status", withCORS(handleAuthStatus))
	http.HandleFunc("/api/auth/start", withCORS(handleAuthStart))
	http.HandleFunc("/api/auth/logout", withCORS(handleAuthLogout))
	http.HandleFunc("/api/auth/reset", withCORS(handleAuthReset))
	http.HandleFunc("/api/contacts", withCORS(handleContacts))
	log.Println("[main] Registered 11 HTTP handlers")

	srv := &http.Server{
		Addr:              "127.0.0.1:8090",
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("[main] Listening on 127.0.0.1:8090 at %s", time.Now().Format(time.RFC3339))
	log.Fatal(srv.ListenAndServe())
}
