package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gopkg.in/yaml.v2"

	"github.com/librescoot/uplink-server/internal/auth"
	"github.com/librescoot/uplink-server/internal/handlers"
	"github.com/librescoot/uplink-server/internal/models"
	"github.com/librescoot/uplink-server/internal/registry"
	"github.com/librescoot/uplink-server/internal/session"
	"github.com/librescoot/uplink-server/internal/storage"
	"github.com/librescoot/uplink-server/internal/store"
	"github.com/librescoot/uplink-server/internal/webui"
)

const version = "1.0.0"

func main() {
	// Check if subcommand is provided
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "add-client":
			addClientCommand()
			return
		case "init":
			initConfigCommand()
			return
		}
	}

	configPath := flag.String("config", "config.yml", "Path to configuration file")
	flag.Parse()

	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	log.Printf("Starting uplink-server v%s", version)

	// Auto-provision a config with random credentials on first run.
	if _, statErr := os.Stat(*configPath); os.IsNotExist(statErr) {
		log.Printf("Config %q not found; generating one with random credentials...", *configPath)
		creds, genErr := createDefaultConfig(*configPath)
		if genErr != nil {
			log.Fatalf("Failed to generate config: %v", genErr)
		}
		printCredentials(*configPath, creds)
	}

	// Load configuration
	config, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Initialize components
	authenticator := auth.NewAuthenticator(config)
	scooterRegistry := registry.New(config, *configPath, authenticator)
	sessions := session.New(24 * time.Hour)
	connMgr := storage.NewConnectionManager(config.Server.MaxConnections)
	responseStore := storage.NewResponseStore(1 * time.Hour)
	stateStore := storage.NewStateStore("data/state.json")
	eventStore := storage.NewEventStore(1000, "data/events.jsonl") // Keep last 1000 events per scooter

	// Durable persistence: telemetry history, events, command history/queue.
	db, err := store.Open("data/uplink.db")
	if err != nil {
		log.Fatalf("Failed to open persistence store: %v", err)
	}
	defer db.Close()
	startStoreSweepers(db)

	// Start stats logger
	connMgr.StartStatsLogger(config.Logging.GetStatsInterval())

	// Initialize handlers
	wsHandler := handlers.NewWebSocketHandler(
		authenticator,
		connMgr,
		responseStore,
		stateStore,
		eventStore,
		db,
		config.Server.GetKeepaliveInterval(),
		config.Server.MessageRateLimit,
		config.Server.GetIdleTimeout(),
	)

	apiHandler := handlers.NewAPIHandler(wsHandler, connMgr, responseStore, stateStore, eventStore, db, scooterRegistry, sessions, config.Auth.Users, config.Auth.APIKey)

	// Setup routes
	if config.Server.EnableWebUI {
		uiHandler, uiErr := webui.Handler()
		if uiErr != nil {
			log.Fatalf("Failed to initialize web UI: %v", uiErr)
		}
		http.Handle("/", uiHandler) // serves index.html, /css, /js, /images from embedded assets

		// WebSocket for web UI real-time updates
		webUIHandler := handlers.NewWebUIHandler(stateStore, eventStore, connMgr, authenticator, sessions, config.Auth.APIKey)
		http.HandleFunc("/ws/web", webUIHandler.HandleWebConnection)

		log.Printf("Web UI enabled at /")
	} else {
		log.Printf("Web UI disabled (API only)")
	}
	http.HandleFunc("/ws", wsHandler.HandleConnection)
	http.HandleFunc("/api/commands", apiHandler.HandleCommands)
	http.HandleFunc("/api/commands/", apiHandler.HandleCommandResponse)
	http.HandleFunc("/api/scooters", apiHandler.HandleScooters)
	http.HandleFunc("/api/scooters/", apiHandler.HandleScooterDetail)
	http.HandleFunc("/api/registry", apiHandler.HandleRegistry)
	http.HandleFunc("/api/login", apiHandler.HandleLogin)
	http.HandleFunc("/api/logout", apiHandler.HandleLogout)

	// Start server
	wsAddr := fmt.Sprintf(":%d", config.Server.WSPort)
	log.Printf("Server listening on %s", wsAddr)
	log.Printf("  WebSocket endpoint: /ws")
	if config.Server.EnableWebUI {
		log.Printf("  Web UI WebSocket: /ws/web")
	}
	log.Printf("  REST API endpoints: /api/commands, /api/scooters")
	log.Printf("Keepalive interval: %s", config.Server.KeepaliveInterval)
	if config.Server.MaxConnections > 0 {
		log.Printf("Max connections: %d", config.Server.MaxConnections)
	}
	if config.Server.MessageRateLimit > 0 {
		log.Printf("Message rate limit: %d msg/s per connection", config.Server.MessageRateLimit)
	}
	if config.Server.GetIdleTimeout() > 0 {
		log.Printf("Idle timeout: %s", config.Server.IdleTimeout)
	}
	log.Printf("Configured scooters: %d", len(config.Auth.Tokens))

	// gorilla/websocket clears these deadlines on upgrade, so they bound only
	// plain HTTP requests and the handshake, not long-lived sockets.
	server := &http.Server{
		Addr:              wsAddr,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		sig := <-sigChan
		log.Printf("Received signal %v, shutting down...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			log.Printf("Shutdown error: %v", err)
		}
	}()

	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
	log.Printf("Server stopped")
}

// telemetryRetention is how long persisted telemetry history is kept.
const telemetryRetention = 30 * 24 * time.Hour

// startStoreSweepers periodically prunes old telemetry and expires stale queued
// commands.
func startStoreSweepers(db *store.Store) {
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			if n, err := db.PruneTelemetryBefore(time.Now().Add(-telemetryRetention)); err != nil {
				log.Printf("[Store] Telemetry prune error: %v", err)
			} else if n > 0 {
				log.Printf("[Store] Pruned %d old telemetry rows", n)
			}
			if n, err := db.ExpireStale(); err != nil {
				log.Printf("[Store] Command expiry error: %v", err)
			} else if n > 0 {
				log.Printf("[Store] Expired %d stale queued commands", n)
			}
		}
	}()
}

func loadConfig(path string) (*models.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var config models.Config
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	// Set defaults
	if config.Server.WSPort == 0 {
		config.Server.WSPort = 8080
	}
	if config.Server.KeepaliveInterval == "" {
		config.Server.KeepaliveInterval = "5m"
	}
	if config.Logging.StatsInterval == "" {
		config.Logging.StatsInterval = "30s"
	}

	return &config, nil
}

// addClientCommand handles the add-client subcommand
func addClientCommand() {
	fs := flag.NewFlagSet("add-client", flag.ExitOnError)
	identifier := fs.String("identifier", "", "Client identifier (required)")
	name := fs.String("name", "", "Human-friendly name (optional)")
	configPath := fs.String("config", "config.yml", "Path to server configuration file")
	endpoint := fs.String("endpoint", "", "Server WebSocket endpoint (e.g., ws://localhost:8080/ws)")

	fs.Parse(os.Args[2:])

	if *identifier == "" {
		fmt.Fprintln(os.Stderr, "Error: -identifier is required")
		fs.PrintDefaults()
		os.Exit(1)
	}

	// Generate secure token (32 bytes = 64 hex chars)
	token, err := generateSecureToken(32)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error generating token: %v\n", err)
		os.Exit(1)
	}

	// Load server config
	config, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading config: %v\n", err)
		os.Exit(1)
	}

	// Initialize tokens map if nil
	if config.Auth.Tokens == nil {
		config.Auth.Tokens = make(map[string]models.ScooterConfig)
	}

	// Check if identifier already exists
	if _, exists := config.Auth.Tokens[*identifier]; exists {
		fmt.Fprintf(os.Stderr, "Error: Identifier '%s' already exists in config\n", *identifier)
		os.Exit(1)
	}

	// Add new client to config
	config.Auth.Tokens[*identifier] = models.ScooterConfig{
		Token: token,
		Name:  *name,
	}

	// Write updated config back to file
	if err := saveConfig(*configPath, config); err != nil {
		fmt.Fprintf(os.Stderr, "Error saving config: %v\n", err)
		os.Exit(1)
	}

	// Create client config
	clientConfig := map[string]any{
		"uplink": map[string]any{
			"identifier": *identifier,
			"token":      token,
		},
	}

	// Add endpoint if provided, otherwise use placeholder
	if *endpoint != "" {
		clientConfig["uplink"].(map[string]any)["endpoint"] = *endpoint
	} else {
		clientConfig["uplink"].(map[string]any)["endpoint"] = "ws://CHANGEME:8080/ws"
	}

	// Marshal client config
	clientData, err := yaml.Marshal(clientConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error marshaling client config: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("✓ Added client '%s' to %s\n\n", *identifier, *configPath)
	fmt.Printf("Client configuration:\n\n")
	fmt.Print(string(clientData))
}

// initConfigCommand handles the init subcommand
func initConfigCommand() {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	configPath := fs.String("config", "config.yml", "Path for config file")

	fs.Parse(os.Args[2:])

	// Check if file already exists
	if _, err := os.Stat(*configPath); err == nil {
		fmt.Fprintf(os.Stderr, "Error: Config file '%s' already exists\n", *configPath)
		fmt.Fprintf(os.Stderr, "Use a different path with -config flag\n")
		os.Exit(1)
	}

	creds, err := createDefaultConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating config: %v\n", err)
		os.Exit(1)
	}
	printCredentials(*configPath, creds)
	fmt.Printf("Add clients from the web UI (top-right +) or: ./uplink-server add-client -identifier <id> -config %s\n", *configPath)
}

// generatedCredentials holds the secrets minted for a fresh config.
type generatedCredentials struct {
	APIKey   string
	Username string
	Password string
}

// createDefaultConfig writes a new config at path with a random API key and a
// random password for a default web-UI user, returning the generated secrets.
func createDefaultConfig(path string) (generatedCredentials, error) {
	apiKey, err := generateSecureToken(32)
	if err != nil {
		return generatedCredentials{}, fmt.Errorf("generate api key: %w", err)
	}
	password, err := generateSecureToken(12)
	if err != nil {
		return generatedCredentials{}, fmt.Errorf("generate password: %w", err)
	}
	const username = "admin"

	config := &models.Config{
		Server: models.ServerConfig{
			WSPort:            8080,
			LPPort:            8081,
			SSEPort:           8082,
			EnableWebUI:       true,
			KeepaliveInterval: "5m",
			LPTimeout:         "24h",
		},
		Auth: models.AuthConfig{
			APIKey: apiKey,
			Tokens: make(map[string]models.ScooterConfig),
			Users:  map[string]string{username: password},
		},
		Storage: models.StorageConfig{
			Type: "memory",
		},
		Logging: models.LoggingConfig{
			Level:         "info",
			StatsInterval: "30s",
		},
	}

	if err := saveConfig(path, config); err != nil {
		return generatedCredentials{}, err
	}
	return generatedCredentials{APIKey: apiKey, Username: username, Password: password}, nil
}

// printCredentials prints the generated secrets once, prominently. They are
// also stored in the config file, but shown here so they are visible in logs.
func printCredentials(path string, creds generatedCredentials) {
	fmt.Printf("\n================ uplink-server credentials ================\n")
	fmt.Printf("  Config:   %s\n", path)
	fmt.Printf("  API key:  %s\n", creds.APIKey)
	fmt.Printf("  Username: %s\n", creds.Username)
	fmt.Printf("  Password: %s\n", creds.Password)
	fmt.Printf("==========================================================\n")
	fmt.Printf("Log in via the web UI, or send the API key as X-API-Key.\n\n")
}

// generateSecureToken generates a cryptographically secure random token
func generateSecureToken(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// saveConfig saves the configuration to a file
func saveConfig(path string, config *models.Config) error {
	data, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}
