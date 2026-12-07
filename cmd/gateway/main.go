package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	storagepb "github.com/makeshift-engineering/penguin-db/gen/go/storage/v1"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/kv"
	"github.com/makeshift-engineering/penguin-db/internal/sql/executor"
	"github.com/makeshift-engineering/penguin-db/internal/wire"
)

// FixedConfigPath defines the mandatory fixed path location for reading JSON configuration.
const FixedConfigPath = "configs/config.json"

// GatewayConfig holds configuration settings for the SQL Wire Protocol Gateway daemon.
type GatewayConfig struct {
	// PGWireHost is the interface the pgwire listener binds to. The gateway
	// has no authentication, so it defaults to loopback; set it to 0.0.0.0
	// or a specific address only on a trusted network.
	PGWireHost  string `json:"pgwire_host"`
	PGWirePort  int    `json:"pgwire_port"`
	StorageAddr string `json:"storage_addr"`
}

// DefaultGatewayConfig provides default fallback values when configuration file is absent.
func DefaultGatewayConfig() *GatewayConfig {
	return &GatewayConfig{
		PGWireHost:  "127.0.0.1",
		PGWirePort:  5433,
		StorageAddr: "127.0.0.1:50051",
	}
}

// LoadFixedConfig reads JSON configuration from configs/config.json if present.
func LoadFixedConfig() *GatewayConfig {
	cfg := DefaultGatewayConfig()
	file, err := os.Open(FixedConfigPath)
	if err != nil {
		return cfg
	}
	defer file.Close()

	var doc struct {
		Gateway *GatewayConfig `json:"gateway"`
		Server  *struct {
			Port int `json:"port"`
		} `json:"server"`
	}
	if err := json.NewDecoder(file).Decode(&doc); err != nil {
		log.Printf("Warning: Error parsing %s (%v), using default settings", FixedConfigPath, err)
		return cfg
	}

	if doc.Gateway != nil {
		if doc.Gateway.PGWireHost != "" {
			cfg.PGWireHost = doc.Gateway.PGWireHost
		}
		if doc.Gateway.PGWirePort != 0 {
			cfg.PGWirePort = doc.Gateway.PGWirePort
		}
		if doc.Gateway.StorageAddr != "" {
			cfg.StorageAddr = doc.Gateway.StorageAddr
		}
	} else if doc.Server != nil && doc.Server.Port != 0 {
		cfg.StorageAddr = fmt.Sprintf("127.0.0.1:%d", doc.Server.Port)
	}

	return cfg
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("Gateway server error: %v", err)
	}
}

func run() error {
	portFlag := flag.Int("port", 0, "PenguinDB pgwire TCP server port (overrides config.json)")
	pFlag := flag.Int("p", 0, "PenguinDB pgwire TCP server port short (overrides config.json)")
	hostFlag := flag.String("host", "", "Interface the pgwire listener binds to (overrides config.json, default 127.0.0.1)")
	storageAddrFlag := flag.String("storage-addr", "", "Remote storage node gRPC address (overrides config.json)")
	flag.Parse()

	cfg := LoadFixedConfig()

	if *portFlag != 0 {
		cfg.PGWirePort = *portFlag
	} else if *pFlag != 0 {
		cfg.PGWirePort = *pFlag
	}

	if *hostFlag != "" {
		cfg.PGWireHost = *hostFlag
	}
	if *storageAddrFlag != "" {
		cfg.StorageAddr = *storageAddrFlag
	}

	log.Printf("Connecting Gateway to storage gRPC server at %s...", cfg.StorageAddr)
	conn, err := grpc.NewClient(cfg.StorageAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("failed to connect to storage node at %s: %w", cfg.StorageAddr, err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	grpcClient := storagepb.NewStorageServiceClient(conn)
	store := kv.NewRemoteKV(grpcClient)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Println("Shutting down PenguinDB SQL Gateway...")
		cancel()
	}()

	cat, err := catalog.NewCatalog(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load catalog from storage at %s: %w", cfg.StorageAddr, err)
	}
	exec := executor.New(store, cat)
	addr := net.JoinHostPort(cfg.PGWireHost, strconv.Itoa(cfg.PGWirePort))
	server := wire.NewServer(addr, exec, cat)

	if ip := net.ParseIP(cfg.PGWireHost); cfg.PGWireHost != "localhost" && (ip == nil || !ip.IsLoopback()) {
		log.Printf("Warning: pgwire listener on %s accepts connections from other hosts without authentication", addr)
	}
	log.Printf("PenguinDB SQL Gateway Server listening on %s (connected to storage node at %s)...", addr, cfg.StorageAddr)
	if err := server.Start(ctx); err != nil {
		return fmt.Errorf("gateway server error: %w", err)
	}
	return nil
}
