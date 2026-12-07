package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"

	tea "charm.land/bubbletea/v2"
)

const FixedConfigPath = "configs/config.json"

// LoadFixedConfig reads JSON configuration from configs/config.json if available.
func LoadFixedConfig() (host string, port int) {
	host = "127.0.0.1"
	port = 5433

	file, err := os.Open(FixedConfigPath)
	if err != nil {
		return host, port
	}
	defer file.Close()

	var doc struct {
		Gateway *struct {
			PGWirePort  int    `json:"pgwire_port"`
			StorageAddr string `json:"storage_addr"`
		} `json:"gateway"`
	}
	if err := json.NewDecoder(file).Decode(&doc); err != nil {
		return host, port
	}

	if doc.Gateway != nil && doc.Gateway.PGWirePort != 0 {
		port = doc.Gateway.PGWirePort
	}

	return host, port
}

func main() {
	cfgHost, cfgPort := LoadFixedConfig()

	hostFlag := flag.String("host", cfgHost, "PenguinDB Gateway host address")
	hFlag := flag.String("h", "", "PenguinDB Gateway host address (short)")
	portFlag := flag.Int("port", cfgPort, "PenguinDB Gateway pgwire TCP port")
	pFlag := flag.Int("p", 0, "PenguinDB Gateway pgwire TCP port (short)")
	userFlag := flag.String("user", "penguin", "Database user name")
	uFlag := flag.String("u", "", "Database user name (short)")
	dbFlag := flag.String("db", "testdb", "Target database name")
	dFlag := flag.String("d", "", "Target database name (short)")
	flag.Parse()

	host := *hostFlag
	if *hFlag != "" {
		host = *hFlag
	}

	port := *portFlag
	if *pFlag != 0 {
		port = *pFlag
	}

	user := *userFlag
	if *uFlag != "" {
		user = *uFlag
	}

	database := *dbFlag
	if *dFlag != "" {
		database = *dFlag
	}

	// Connect custom PGWire client over TCP (Trust authentication, no password required)
	client := NewPGClient(host, port, user, database)
	if err := client.Connect(); err != nil {
		fmt.Printf("\x1b[31mError connecting to PenguinDB Gateway at %s:%d\x1b[0m\n", host, port)
		fmt.Printf("Details: %s\n\n", sanitizeText(err.Error()))
		fmt.Println("Please ensure the PenguinDB storage node and SQL Gateway are running:")
		fmt.Println("  make    (starts the storage node and gateway, then opens the CLI)")
		os.Exit(1)
	}

	// Initialize Bubbletea TUI Program in standard inline terminal mode
	m := NewModel(client, host, port, database)
	p := tea.NewProgram(m)

	if _, err := p.Run(); err != nil {
		log.Fatalf("CLI TUI Error: %v", err)
	}
}
