package cmd

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"

	"github.com/op/go-logging"
)

func runAgentCommand(args []string) int {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	hubURL := fs.String("hub", "", "Hub panel base URL (e.g. https://hub.example.com:2095/app)")
	nodeKey := fs.String("node-key", "", "Node key issued by the hub")
	secret := fs.String("secret", "", "Node secret issued by the hub")
	monitorOnly := fs.Bool("monitor-only", false, "Report server telemetry only (do not proxy panel requests)")
	localAPI := fs.String("local-api", "", "Local s-ui apiv2 URL for relay mode (e.g. http://127.0.0.1:2095/app/apiv2)")
	localToken := fs.String("local-token", "", "Local s-ui API token for relay mode")
	insecure := fs.Bool("insecure", false, "Skip TLS certificate verification when connecting to the hub")
	interval := fs.Duration("interval", 5*time.Second, "Heartbeat report interval")
	netIface := fs.String("net-iface", "", "Network interface to measure bandwidth on (optional)")
	egressV4URL := fs.String("egress-v4-url", "", "Custom IPv4 egress probe URL(s), comma-separated, or 'disabled'")
	egressV6URL := fs.String("egress-v6-url", "", "Custom IPv6 egress probe URL(s), comma-separated, or 'disabled'")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *hubURL == "" {
		*hubURL = os.Getenv("SUI_HUB_URL")
	}
	if *nodeKey == "" {
		*nodeKey = os.Getenv("SUI_HUB_NODE_KEY")
	}
	if *secret == "" {
		*secret = os.Getenv("SUI_HUB_SECRET")
	}
	if *hubURL == "" || *nodeKey == "" || *secret == "" {
		fmt.Fprintln(os.Stderr, "agent requires --hub, --node-key, and --secret")
		fs.Usage()
		return 2
	}

	mode := model.NodeCapabilityMonitor
	if *localAPI != "" && !*monitorOnly {
		mode = model.NodeCapabilityRelay
	}

	logger.InitLogger(logging.INFO)
	agent, err := service.NewNodeAgent(service.NodeAgentConfig{
		HubURL:      *hubURL,
		NodeKey:     *nodeKey,
		Secret:      *secret,
		Mode:        mode,
		Insecure:    *insecure,
		Interval:    *interval,
		LocalAPI:    *localAPI,
		LocalToken:  *localToken,
		NetIface:    *netIface,
		EgressV4URL: *egressV4URL,
		EgressV6URL: *egressV6URL,
		AppVersion:  config.GetVersion(),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent init failed:", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Infof("starting s-ui agent (mode=%s, nodeKey=%s, hub=%s)", mode, *nodeKey, *hubURL)
	if err := agent.Run(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "agent exited with error:", err)
		return 1
	}
	return 0
}
