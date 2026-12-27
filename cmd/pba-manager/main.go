package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"

	"jogiken.com/internet/pba-manager/internal/allocator"
	"jogiken.com/internet/pba-manager/internal/api"
	"jogiken.com/internet/pba-manager/internal/config"
	"jogiken.com/internet/pba-manager/internal/controller"
	vicimetrics "jogiken.com/internet/pba-manager/internal/metrics/vici"
	"jogiken.com/internet/pba-manager/internal/nft"
	"jogiken.com/internet/pba-manager/internal/pglog"
	"jogiken.com/internet/pba-manager/internal/redisstore"
	"jogiken.com/internet/pba-manager/internal/schema"
	"jogiken.com/internet/pba-manager/internal/strongswan"
)

var configPath string

func main() {
	root := &cobra.Command{
		Use:   "pba-manager",
		Short: "PBA Manager: per-user CGNAT port block allocation for strongSwan",
	}
	root.PersistentFlags().StringVar(&configPath, "config", "/etc/pba-manager/config.yaml", "config file path")

	root.AddCommand(
		cmdMigrate(),
		cmdInitRedis(),
		cmdAllocate(),
		cmdRelease(),
		cmdList(),
		cmdReconcile(),
		cmdDaemon(),
		cmdController(),
		cmdAgent(),
	)

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// ---------- shared helpers ----------

// resolveAPIToken reads the controller API bearer token from
// PBA_API_TOKEN or PBA_API_TOKEN_FILE (§8 of docs/containerization-migration.md).
func resolveAPIToken() (string, error) {
	token, err := config.ResolveSecret("", "PBA_API_TOKEN", "PBA_API_TOKEN_FILE")
	if err != nil {
		return "", fmt.Errorf("resolve API token: %w", err)
	}
	if token == "" {
		return "", nil
	}
	if len(token) < 32 || len(token) > 512 {
		return "", fmt.Errorf("API token must be 32-512 bytes")
	}
	for _, r := range token {
		if r < 0x21 || r > 0x7e {
			return "", fmt.Errorf("API token contains non-printable or non-ASCII characters")
		}
	}
	return token, nil
}

func newMetricsServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}
}

// flushConntrack removes flows created under an older lease generation.
// Otherwise Linux may keep applying an old NAT decision after nftables has
// assigned the same VPN address to a different public IP/port block.
func flushConntrack(ctx context.Context, vpnIP string) error {
	ip := net.ParseIP(vpnIP)
	if ip == nil || ip.To4() == nil {
		return fmt.Errorf("invalid VPN IPv4 address %q", vpnIP)
	}
	out, err := exec.CommandContext(ctx, "conntrack", "-D", "-s", ip.String()).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "0 flow entries have been deleted") {
		return fmt.Errorf("conntrack delete for %s: %w: %s", vpnIP, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// newInProcessController builds a Controller plus its own Redis/PostgreSQL
// connections, for the legacy CLI subcommands (allocate/release/reconcile/
// list/daemon) that call controller logic in-process rather than over HTTP.
// The caller must Close() both returned resources.
func newInProcessController(ctx context.Context, cfg *config.Config) (*controller.Controller, *redisstore.Store, *pglog.PGLog, error) {
	store, err := redisstore.New(cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	pg, err := pglog.New(ctx, cfg.Postgres.DSN)
	if err != nil {
		store.Close()
		return nil, nil, nil, err
	}
	ctl := controller.New(store, pg, cfg, "")
	return ctl, store, pg, nil
}

// regenerateNft rebuilds the nftables chain from the controller's current
// active lease set. Failures are logged, not fatal: a subsequent reconcile
// will retry.
func regenerateNft(ctx context.Context, ctl *controller.Controller, cfg *config.Config) {
	leases, err := ctl.ListLeases(ctx)
	if err != nil {
		log.Printf("WARNING: list leases for nft regen: %v", err)
		return
	}
	if err := nft.Regenerate(cfg.Nftables.Table, cfg.Nftables.Chain, cfg.ExternalInterface, leases); err != nil {
		log.Printf("WARNING: nftables regen failed (reconcile to fix): %v", err)
	}
}

func toAPISAInfos(sas []strongswan.SAInfo) []api.SAInfo {
	out := make([]api.SAInfo, 0, len(sas))
	for _, sa := range sas {
		out = append(out, api.SAInfo{
			Username:    sa.Username,
			VpnIP:       sa.VpnIP,
			ClientIP:    sa.ClientIP,
			IKEUniqueID: sa.IKEUniqueID,
		})
	}
	return out
}

func updateViciMetrics(stats []strongswan.SAStats) {
	vicimetrics.IKESACount.Set(float64(len(stats)))
	vicimetrics.UserBytesIn.Reset()
	vicimetrics.UserBytesOut.Reset()
	for _, s := range stats {
		vicimetrics.UserBytesIn.WithLabelValues(s.Username, s.VpnIP).Set(float64(s.BytesIn))
		vicimetrics.UserBytesOut.WithLabelValues(s.Username, s.VpnIP).Set(float64(s.BytesOut))
	}
}

// requestID generates a reasonably unique CLI-originated request_id (manual
// admin invocations are not retried, so uniqueness rather than stability is
// all that's required here).
func requestID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// ---------- migrate ----------

func cmdMigrate() *cobra.Command {
	return &cobra.Command{
		Use:   "migrate",
		Short: "Apply pending v2 database migrations",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			applied, err := schema.Migrate(ctx, cfg.Postgres.DSN)
			for _, name := range applied {
				fmt.Fprintf(cmd.OutOrStdout(), "applied %s\n", name)
			}
			if err != nil {
				return fmt.Errorf("migrate: %w", err)
			}
			if len(applied) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "already up to date")
			}
			return nil
		},
	}
}

// ---------- init-redis ----------

func cmdInitRedis() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init-redis",
		Short: "Initialize Redis port pools from config",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			store, err := redisstore.New(cfg)
			if err != nil {
				return err
			}
			defer store.Close()

			ctx := context.Background()
			if err := controller.InitPools(ctx, store, force); err != nil {
				return err
			}
			total := allocator.TotalSlots(cfg.PublicIPs, cfg.PortStart, cfg.PortEnd, cfg.MinSlotSize)
			fmt.Printf("initialized %d total slots across %d public IPs\n", total, len(cfg.PublicIPs))
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "re-initialize pools even if active leases exist (DANGEROUS: hands out in-use ports)")
	return cmd
}

// ---------- allocate ----------

func cmdAllocate() *cobra.Command {
	var username, vpnIP, clientIP string
	cmd := &cobra.Command{
		Use:   "allocate",
		Short: "Manually allocate a port block for a VPN user",
		RunE: func(cmd *cobra.Command, args []string) error {
			if username == "" || vpnIP == "" {
				return fmt.Errorf("--username and --vpn-ip are required")
			}
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			ctx := context.Background()
			ctl, store, pg, err := newInProcessController(ctx, cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			defer pg.Close(ctx)

			lease, err := ctl.Allocate(ctx, api.AllocateRequest{
				Username: username, VpnIP: vpnIP, ClientIP: clientIP, RequestID: requestID("cli-allocate"),
			})
			if err != nil {
				return err
			}
			regenerateNft(ctx, ctl, cfg)

			fmt.Printf("allocated: %s -> %s:%d-%d (session %d, block %d)\n",
				vpnIP, lease.PublicIP, lease.PortStart, lease.PortEnd, lease.PgSessionID, lease.PortEnd-lease.PortStart+1)
			return nil
		},
	}
	cmd.Flags().StringVar(&username, "username", "", "VPN username")
	cmd.Flags().StringVar(&vpnIP, "vpn-ip", "", "VPN virtual IP")
	cmd.Flags().StringVar(&clientIP, "client-ip", "", "client real IP address (optional)")
	return cmd
}

// ---------- release ----------

func cmdRelease() *cobra.Command {
	var vpnIP string
	cmd := &cobra.Command{
		Use:   "release",
		Short: "Manually release a port block for a VPN user",
		RunE: func(cmd *cobra.Command, args []string) error {
			if vpnIP == "" {
				return fmt.Errorf("--vpn-ip is required")
			}
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			ctx := context.Background()
			ctl, store, pg, err := newInProcessController(ctx, cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			defer pg.Close(ctx)

			leases, err := ctl.ListLeases(ctx)
			if err != nil {
				return err
			}
			var generation int64
			for _, lease := range leases {
				if lease.VpnIP == vpnIP {
					generation = lease.Generation
					break
				}
			}
			if generation == 0 {
				fmt.Printf("already released: %s\n", vpnIP)
				return nil
			}
			if err := ctl.Release(ctx, api.ReleaseRequest{VpnIP: vpnIP, Generation: generation, RequestID: requestID("cli-release")}); err != nil {
				return err
			}
			regenerateNft(ctx, ctl, cfg)

			fmt.Printf("released: %s\n", vpnIP)
			return nil
		},
	}
	cmd.Flags().StringVar(&vpnIP, "vpn-ip", "", "VPN virtual IP")
	return cmd
}

// ---------- list ----------

func cmdList() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List current active leases and pool usage",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			store, err := redisstore.New(cfg)
			if err != nil {
				return err
			}
			defer store.Close()

			ctx := context.Background()
			leases, err := store.ListAllLeases(ctx)
			if err != nil {
				return err
			}
			freeRatio, err := store.FreeRatio(ctx)
			if err != nil {
				return err
			}
			total := allocator.TotalSlots(cfg.PublicIPs, cfg.PortStart, cfg.PortEnd, cfg.MinSlotSize)
			free := int(float64(total) * freeRatio)

			fmt.Printf("pool: %d/%d slots free (%.1f%%), next block: %d ports\n\n",
				free, total, freeRatio*100,
				allocator.DetermineN(freeRatio, cfg.AdaptiveTiers, cfg.MinSlotSize)*cfg.MinSlotSize)

			if len(leases) == 0 {
				fmt.Println("no active leases")
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "VPN_IP\tUSERNAME\tCLIENT_IP\tPUBLIC_IP\tPORT_RANGE\tBLOCK\tGEN\tCONNECTED_AT")
			for _, l := range leases {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d-%d\t%d\t%d\t%s\n",
					l.VpnIP, l.Username, l.ClientIP, l.PublicIP, l.PortStart, l.PortEnd,
					l.PortEnd-l.PortStart+1, l.Generation, l.ConnectedAt.Format(time.RFC3339))
			}
			return w.Flush()
		},
	}
}

// ---------- reconcile ----------

func cmdReconcile() *cobra.Command {
	return &cobra.Command{
		Use:   "reconcile",
		Short: "Reconcile Redis leases with VICI active SAs and rebuild nftables",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			ctx := context.Background()
			ctl, store, pg, err := newInProcessController(ctx, cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			defer pg.Close(ctx)

			vc, err := strongswan.New(cfg.VICI.SocketPath)
			if err != nil {
				return fmt.Errorf("vici: %w", err)
			}
			defer vc.Close()

			return runReconcileOnce(ctx, ctl, cfg, vc)
		},
	}
}

// runReconcileOnce performs one full reconcile pass: query VICI for active
// SAs, reconcile the controller's Redis/PG state against them, rebuild
// nftables, and refresh VICI-derived metrics.
func runReconcileOnce(ctx context.Context, ctl *controller.Controller, cfg *config.Config, vc *strongswan.Client) error {
	activeSAs, err := vc.ListActiveSAs(ctx)
	if err != nil {
		return fmt.Errorf("list-sas: %w", err)
	}
	activeIdentities := make(map[string]string, len(activeSAs))
	for _, sa := range activeSAs {
		activeIdentities[sa.VpnIP] = sa.Username
	}
	leases, err := ctl.ListLeases(ctx)
	if err != nil {
		return fmt.Errorf("list leases before reconcile: %w", err)
	}
	for _, lease := range leases {
		username, active := activeIdentities[lease.VpnIP]
		if !active || username != lease.Username {
			if err := flushConntrack(ctx, lease.VpnIP); err != nil {
				return fmt.Errorf("refusing to release/reuse port block: %w", err)
			}
		}
	}
	if _, err := ctl.Reconcile(ctx, toAPISAInfos(activeSAs)); err != nil {
		return fmt.Errorf("reconcile: %w", err)
	}
	regenerateNft(ctx, ctl, cfg)

	if saStats, err := vc.ListSAStats(ctx); err != nil {
		log.Printf("WARNING: list-sas stats: %v", err)
	} else {
		updateViciMetrics(saStats)
	}
	return nil
}

// ---------- daemon (legacy: combined controller+agent in one process) ----------

func cmdDaemon() *cobra.Command {
	var reconcileInterval int
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run as a single combined process (legacy): allocation logic + VICI + nftables in one binary",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			return runDaemon(cfg, time.Duration(reconcileInterval)*time.Second)
		},
	}
	cmd.Flags().IntVar(&reconcileInterval, "reconcile-interval", 60, "periodic reconcile interval in seconds")
	return cmd
}

func runDaemon(cfg *config.Config, reconcileInterval time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Printf("pba-manager daemon starting")

	ctl, store, pg, err := newInProcessController(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	defer pg.Close(ctx)

	if err := pg.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	go func() {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.Handler())
		log.Printf("metrics server listening on %s", cfg.Metrics.ListenAddr)
		if err := newMetricsServer(cfg.Metrics.ListenAddr, mux).ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("metrics server error: %v", err)
		}
	}()

	reconcileFull := func() {
		vc, err := strongswan.New(cfg.VICI.SocketPath)
		if err != nil {
			log.Printf("WARNING: reconcile: vici connect: %v", err)
			return
		}
		defer vc.Close()
		if err := runReconcileOnce(ctx, ctl, cfg, vc); err != nil {
			log.Printf("WARNING: reconcile: %v", err)
		}
	}

	// Initial reconcile on startup.
	reconcileFull()

	events := make(chan strongswan.VICIEvent, 64)
	reconnected := make(chan struct{}, 1)
	onConnect := func() {
		select {
		case reconnected <- struct{}{}:
		default:
		}
	}

	reconnectDelay := time.Duration(cfg.VICI.ReconnectDelay) * time.Second
	go strongswan.RunWithReconnect(ctx, cfg.VICI.SocketPath, reconnectDelay, events, onConnect, log.Printf)

	// generations tracks the last known lease generation per VPN IP, so a
	// child-down event can request a conditional (generation-matched)
	// release instead of an unconditional one. It is only ever touched
	// from this single select loop, so no locking is needed (§12).
	generations := make(map[string]int64)
	refreshGenerations := func() {
		leases, err := ctl.ListLeases(ctx)
		if err != nil {
			log.Printf("WARNING: refresh generations: list leases: %v", err)
			return
		}
		nextGenerations := make(map[string]int64, len(leases))
		for _, l := range leases {
			nextGenerations[l.VpnIP] = l.Generation
			if previous, exists := generations[l.VpnIP]; !exists || previous != l.Generation {
				if err := flushConntrack(ctx, l.VpnIP); err != nil {
					log.Printf("CRITICAL: %v", err)
				}
			}
		}
		for vpnIP := range generations {
			if _, exists := nextGenerations[vpnIP]; !exists {
				if err := flushConntrack(ctx, vpnIP); err != nil {
					log.Printf("CRITICAL: %v", err)
				}
			}
		}
		generations = nextGenerations
	}
	refreshGenerations()

	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("daemon shutting down")
			return nil

		case <-reconnected:
			log.Printf("vici reconnected: running full reconcile before resuming events")
			reconcileFull()
			refreshGenerations()

		case evt := <-events:
			if evt.Up {
				log.Printf("event: child-up username=%s vpn_ip=%s", evt.Info.Username, evt.Info.VpnIP)
				reqID := childEventRequestID("child-up", evt.Info)
				lease, err := ctl.Allocate(ctx, api.AllocateRequest{
					Username: evt.Info.Username, VpnIP: evt.Info.VpnIP, ClientIP: evt.Info.ClientIP, RequestID: reqID,
				})
				if err != nil {
					log.Printf("ERROR: allocate %s: %v", evt.Info.VpnIP, err)
				} else {
					if previous, exists := generations[evt.Info.VpnIP]; !exists || previous != lease.Generation {
						if err := flushConntrack(ctx, evt.Info.VpnIP); err != nil {
							log.Printf("CRITICAL: %v", err)
						}
					}
					generations[evt.Info.VpnIP] = lease.Generation
					regenerateNft(ctx, ctl, cfg)
				}
			} else {
				log.Printf("event: child-down vpn_ip=%s", evt.Info.VpnIP)
				gen, known := generations[evt.Info.VpnIP]
				if !known {
					log.Printf("event: child-down for %s but no known generation locally; deferring to reconcile", evt.Info.VpnIP)
					continue
				}
				gone, err := confirmSAGone(ctx, cfg.VICI.SocketPath, evt.Info.VpnIP)
				if err != nil {
					log.Printf("WARNING: confirm SA gone for %s: %v; deferring to reconcile", evt.Info.VpnIP, err)
					continue
				}
				if !gone {
					log.Printf("event: child-down for %s but an SA is still active (rekey/reauth); not releasing", evt.Info.VpnIP)
					continue
				}
				if err := flushConntrack(ctx, evt.Info.VpnIP); err != nil {
					log.Printf("CRITICAL: %v; refusing to release/reuse its port block", err)
					continue
				}
				reqID := childEventRequestID("child-down", evt.Info)
				if err := ctl.Release(ctx, api.ReleaseRequest{VpnIP: evt.Info.VpnIP, Generation: gen, RequestID: reqID}); err != nil {
					log.Printf("ERROR: release %s: %v", evt.Info.VpnIP, err)
				} else {
					delete(generations, evt.Info.VpnIP)
					regenerateNft(ctx, ctl, cfg)
				}
			}

		case <-ticker.C:
			reconcileFull()
			refreshGenerations()
		}
	}
}

func childEventRequestID(prefix string, info strongswan.SAInfo) string {
	if info.IKEUniqueID != "" {
		return fmt.Sprintf("%s:%s:%s:%d", prefix, info.IKEUniqueID, info.VpnIP, time.Now().UnixNano())
	}
	return prefix + ":" + info.VpnIP + ":" + fmt.Sprint(time.Now().UnixNano())
}

func confirmSAGone(ctx context.Context, socketPath, vpnIP string) (bool, error) {
	vc, err := strongswan.New(socketPath)
	if err != nil {
		return false, err
	}
	defer vc.Close()
	return vc.ConfirmSAGone(ctx, vpnIP)
}

// ---------- controller (HTTP API server) ----------

func cmdController() *cobra.Command {
	return &cobra.Command{
		Use:   "controller",
		Short: "Run the HTTP controller: allocation logic + API (§10 Phase 1)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			return runController(cfg)
		},
	}
}

func runController(cfg *config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	token, err := resolveAPIToken()
	if err != nil {
		return err
	}
	if token == "" {
		return fmt.Errorf("PBA_API_TOKEN or PBA_API_TOKEN_FILE must be set")
	}

	store, err := redisstore.New(cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	pg, err := pglog.New(ctx, cfg.Postgres.DSN)
	if err != nil {
		return err
	}
	defer pg.Close(ctx)

	if err := pg.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	ctl := controller.New(store, pg, cfg, token)
	srv := controller.NewServer(cfg.Controller.ListenAddr, ctl.Handler())

	errCh := make(chan error, 1)
	go func() {
		log.Printf("pba-controller listening on %s", cfg.Controller.ListenAddr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		log.Printf("controller shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}
}

// ---------- agent (VICI subscriber + nftables owner) ----------

func cmdAgent() *cobra.Command {
	var reconcileInterval int
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run the agent: VICI events -> controller API -> nftables (§10 Phase 1)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			interval := time.Duration(reconcileInterval) * time.Second
			if !cmd.Flags().Changed("reconcile-interval") && cfg.Agent.ReconcileIntervalSec > 0 {
				interval = time.Duration(cfg.Agent.ReconcileIntervalSec) * time.Second
			}
			return runAgent(cfg, interval)
		},
	}
	cmd.Flags().IntVar(&reconcileInterval, "reconcile-interval", 60, "periodic reconcile interval in seconds")
	return cmd
}

func runAgent(cfg *config.Config, reconcileInterval time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	token, err := resolveAPIToken()
	if err != nil {
		return err
	}
	if token == "" {
		return fmt.Errorf("PBA_API_TOKEN or PBA_API_TOKEN_FILE must be set")
	}

	client := api.New(cfg.Agent.ControllerURL, token)
	log.Printf("pba-agent starting (controller=%s)", cfg.Agent.ControllerURL)

	go func() {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.Handler())
		log.Printf("agent metrics listening on %s", cfg.Metrics.ListenAddr)
		if err := newMetricsServer(cfg.Metrics.ListenAddr, mux).ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("metrics server error: %v", err)
		}
	}()

	// generations tracks the last known lease generation per VPN IP, so a
	// child-down event can ask the controller for a conditional
	// (generation-matched) release. Rebuilt from the controller's
	// authoritative lease list on every regenNft call; only ever touched
	// from this single select loop (§12), so no locking is needed.
	generations := make(map[string]int64)

	regenNft := func() {
		leases, err := client.ListLeases(ctx)
		if err != nil {
			log.Printf("WARNING: list leases for nft regen: %v", err)
			return
		}
		nextGenerations := make(map[string]int64, len(leases))
		for _, l := range leases {
			nextGenerations[l.VpnIP] = l.Generation
			if previous, exists := generations[l.VpnIP]; !exists || previous != l.Generation {
				if err := flushConntrack(ctx, l.VpnIP); err != nil {
					log.Printf("CRITICAL: %v", err)
				}
			}
		}
		for vpnIP := range generations {
			if _, exists := nextGenerations[vpnIP]; !exists {
				if err := flushConntrack(ctx, vpnIP); err != nil {
					log.Printf("CRITICAL: %v", err)
				}
			}
		}
		if err := nft.Regenerate(cfg.Nftables.Table, cfg.Nftables.Chain, cfg.ExternalInterface, leases); err != nil {
			log.Printf("WARNING: nftables regen failed: %v", err)
			return
		}
		generations = nextGenerations
	}

	reconcileFull := func() {
		vc, err := strongswan.New(cfg.VICI.SocketPath)
		if err != nil {
			log.Printf("WARNING: reconcile: vici connect: %v", err)
			return
		}
		defer vc.Close()

		activeSAs, err := vc.ListActiveSAs(ctx)
		if err != nil {
			log.Printf("WARNING: reconcile: list-sas: %v", err)
			return
		}
		activeVPNIPs := make(map[string]string, len(activeSAs))
		for _, sa := range activeSAs {
			activeVPNIPs[sa.VpnIP] = sa.Username
		}
		if leases, listErr := client.ListLeases(ctx); listErr != nil {
			log.Printf("WARNING: reconcile: preflight list leases: %v", listErr)
			return
		} else {
			flushFailed := false
			for _, lease := range leases {
				username, active := activeVPNIPs[lease.VpnIP]
				if !active || username != lease.Username {
					if err := flushConntrack(ctx, lease.VpnIP); err != nil {
						log.Printf("CRITICAL: %v", err)
						flushFailed = true
					}
				}
			}
			if flushFailed {
				log.Printf("CRITICAL: reconcile aborted before releasing port blocks because conntrack cleanup failed")
				return
			}
		}
		if _, err := client.Reconcile(ctx, api.ReconcileRequest{ActiveSAs: toAPISAInfos(activeSAs)}); err != nil {
			log.Printf("WARNING: reconcile: controller call: %v", err)
			return
		}
		regenNft()

		if saStats, err := vc.ListSAStats(ctx); err != nil {
			log.Printf("WARNING: list-sas stats: %v", err)
		} else {
			updateViciMetrics(saStats)
		}
	}

	// Startup: full reconcile before subscribing to events, so the agent
	// starts from an authoritative snapshot rather than an empty one.
	reconcileFull()

	events := make(chan strongswan.VICIEvent, 64)
	reconnected := make(chan struct{}, 1)
	onConnect := func() {
		select {
		case reconnected <- struct{}{}:
		default:
		}
	}
	reconnectDelay := time.Duration(cfg.VICI.ReconnectDelay) * time.Second
	go strongswan.RunWithReconnect(ctx, cfg.VICI.SocketPath, reconnectDelay, events, onConnect, log.Printf)

	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("agent shutting down")
			return nil

		case <-reconnected:
			log.Printf("vici reconnected: running full reconcile before resuming events")
			reconcileFull()

		case evt := <-events:
			if evt.Up {
				log.Printf("event: child-up username=%s vpn_ip=%s", evt.Info.Username, evt.Info.VpnIP)
				reqID := childEventRequestID("child-up", evt.Info)
				_, err := client.Allocate(ctx, api.AllocateRequest{
					Username: evt.Info.Username, VpnIP: evt.Info.VpnIP, ClientIP: evt.Info.ClientIP, RequestID: reqID,
				})
				if err != nil {
					log.Printf("ERROR: allocate %s: %v", evt.Info.VpnIP, err)
				} else {
					regenNft()
				}
			} else {
				log.Printf("event: child-down vpn_ip=%s", evt.Info.VpnIP)
				gen, known := generations[evt.Info.VpnIP]
				if !known {
					log.Printf("event: child-down for %s but no known generation locally; deferring to reconcile", evt.Info.VpnIP)
					continue
				}
				gone, err := confirmSAGone(ctx, cfg.VICI.SocketPath, evt.Info.VpnIP)
				if err != nil {
					log.Printf("WARNING: confirm SA gone for %s: %v; deferring to reconcile", evt.Info.VpnIP, err)
					continue
				}
				if !gone {
					log.Printf("event: child-down for %s but an SA is still active (rekey/reauth); not releasing", evt.Info.VpnIP)
					continue
				}
				if err := flushConntrack(ctx, evt.Info.VpnIP); err != nil {
					log.Printf("CRITICAL: %v; refusing to release/reuse its port block", err)
					continue
				}
				reqID := childEventRequestID("child-down", evt.Info)
				if err := client.Release(ctx, api.ReleaseRequest{VpnIP: evt.Info.VpnIP, Generation: gen, RequestID: reqID}); err != nil {
					log.Printf("ERROR: release %s: %v", evt.Info.VpnIP, err)
				} else {
					regenNft()
				}
			}

		case <-ticker.C:
			reconcileFull()
		}
	}
}
