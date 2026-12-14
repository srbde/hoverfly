package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/charmbracelet/log"
	"github.com/srbde/hoverfly/rpc"
	"github.com/srbde/hoverfly/state"
)

func main() {
	host := flag.String("host", "127.0.0.1", "host/interface to listen on")
	port := flag.Int("port", 8090, "port to listen on")
	dbPath := flag.String("db", "", "path to BadgerDB directory (default is in-memory ephemeral)")
	reset := flag.Bool("reset", false, "reset/wipe the database directory on startup")
	debug := flag.Bool("debug", false, "enable verbose debug logging (logs every RPC call)")
	strict := flag.Bool("strict", false, "run server in strict mode (verifies state and disables fallbacks)")
	blockInterval := flag.Duration("block-interval", 3*time.Second, "block production interval (e.g. 1s, 3s)")
	libLag := flag.Uint("lib-lag", 10, "blocks behind head_block_number for last_irreversible_block_num")
	powerdownInterval := flag.Duration("powerdown-interval", 7*24*time.Hour, "powerdown tranche interval (e.g. 10s for fast devnet testing)")
	savingsInterval := flag.Duration("savings-interval", 3*24*time.Hour, "savings withdrawal maturity interval (e.g. 10s for fast devnet testing)")
	flag.Parse()

	fmt.Println("=====================================================")
	fmt.Println("     🛸 HOVERFLY - HIVE MOCK BLOCKCHAIN SERVER 🛸")
	fmt.Println("=====================================================")

	// 1. Initialize State Manager
	s, err := state.NewState(*dbPath, *reset)
	if err != nil {
		log.Fatalf("Fatal: failed to initialize state manager: %v", err)
	}
	defer s.Close()

	if *dbPath == "" {
		log.Info("State Manager: Ephemeral Mode (In-Memory)")
	} else {
		log.Infof("State Manager: Persistent Mode (Directory: %s)", *dbPath)
		if *reset {
			log.Info("State Manager: Wiped and reset database directory")
		}
	}

	if *debug {
		log.SetLevel(log.DebugLevel)
		log.Info("Logging: Debug Mode Enabled (Verbose RPC logs)")
	}

	// 2. Print Seeded Accounts & Rotating Key Pairs
	fmt.Println("🔑 Seeded Accounts & Rotating Key Pairs:")
	if alice, err := s.GetAccount("alice"); err == nil && alice != nil {
		fmt.Printf("  👤 @%s\n", alice.Name)
		fmt.Printf("     🔑 Active  - Pub: %s\n", alice.ActiveKey)
		fmt.Printf("                - WIF: %s\n", alice.ActivePrivateKey)
		fmt.Printf("     🔑 Posting - Pub: %s\n", alice.PostingKey)
		fmt.Printf("                - WIF: %s\n", alice.PostingPrivateKey)
	}
	if bob, err := s.GetAccount("bob"); err == nil && bob != nil {
		fmt.Printf("  👤 @%s\n", bob.Name)
		fmt.Printf("     🔑 Active  - Pub: %s\n", bob.ActiveKey)
		fmt.Printf("                - WIF: %s\n", bob.ActivePrivateKey)
		fmt.Printf("     🔑 Posting - Pub: %s\n", bob.PostingKey)
		fmt.Printf("                - WIF: %s\n", bob.PostingPrivateKey)
	}
	fmt.Println("=====================================================")

	// 3. Start Background Block Ticker (simulate block generation every 3 seconds)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		interval := *blockInterval
		if interval <= 0 {
			interval = 3 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				props, err := s.GetDynamicProperties()
				if err == nil && props != nil {
					props.HeadBlockNumber++
					lag := uint32(*libLag)
					if props.HeadBlockNumber > lag {
						props.LastIrreversibleBlockNum = props.HeadBlockNumber - lag
					} else {
						props.LastIrreversibleBlockNum = 0
					}
					props.Time = time.Now().UTC().Format("2006-01-02T15:04:05")
					props.HeadBlockID = state.BlockID(props.HeadBlockNumber)
					if err := s.SaveDynamicProperties(props); err != nil {
						log.Warnf("Block Generator: failed to save dynamic properties: %v", err)
					}
				}
				if err := s.ProcessScheduledWithdrawals(time.Now().UTC(), *powerdownInterval); err != nil {
					log.Warnf("Scheduler: failed to process scheduled withdrawals: %v", err)
				}
			}
		}
	}()
	log.Infof("Block Generator: Active (interval=%s, lib_lag=%d, powerdown=%s, savings=%s)", *blockInterval, *libLag, *powerdownInterval, *savingsInterval)

	// 4. Set up JSON-RPC Handler
	handler := rpc.NewRPCHandler(s, *debug, *strict)
	handler.SetIntervals(*powerdownInterval, *savingsInterval)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			dbMode := "Ephemeral (In-Memory)"
			if *dbPath != "" {
				dbMode = fmt.Sprintf("Persistent (%s)", *dbPath)
			}
			fmt.Fprintf(w, "🛸 Hoverfly Mock Hive Server is running!\nMode: %s\nPort: %d\nTime: %s\n", dbMode, *port, time.Now().UTC().Format(time.RFC3339))
			return
		}
		handler.ServeHTTP(w, r)
	})

	server := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", *host, *port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Warnf("Server: graceful shutdown failed: %v", err)
		}
	}()

	log.Infof("Server: Listening on http://%s:%d", *host, *port)
	fmt.Println("=====================================================")

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Fatal: HTTP server error: %v", err)
	}
}
