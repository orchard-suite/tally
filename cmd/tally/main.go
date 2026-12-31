// Command tally is the estate cost meter: it collects what each workload,
// host, agent, and job costs, exports it over OTLP, and serves one board.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/orchard-suite/platformkit/v3/faro"
	"github.com/orchard-suite/platformkit/v3/telemetry"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/internal/catalog"
	"github.com/orchard-suite/tally/internal/client"
	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/actions"
	"github.com/orchard-suite/tally/internal/collect/advisor"
	"github.com/orchard-suite/tally/internal/collect/aispend"
	"github.com/orchard-suite/tally/internal/collect/azure"
	"github.com/orchard-suite/tally/internal/collect/billed"
	"github.com/orchard-suite/tally/internal/collect/cost"
	"github.com/orchard-suite/tally/internal/collect/gateway"
	"github.com/orchard-suite/tally/internal/collect/intune"
	"github.com/orchard-suite/tally/internal/collect/kubernetes"
	"github.com/orchard-suite/tally/internal/collect/machines"
	"github.com/orchard-suite/tally/internal/collect/power"
	"github.com/orchard-suite/tally/internal/collect/promapi"
	"github.com/orchard-suite/tally/internal/collect/runners"
	"github.com/orchard-suite/tally/internal/collect/subscriptions"
	"github.com/orchard-suite/tally/internal/collect/vantage"
	"github.com/orchard-suite/tally/internal/estate"
	"github.com/orchard-suite/tally/internal/explain"
	"github.com/orchard-suite/tally/internal/ledger"
	"github.com/orchard-suite/tally/internal/server"
	"github.com/orchard-suite/tally/internal/ship"
	"github.com/orchard-suite/tally/internal/tender"
)

// version is set at build time from VERSION.
var version = "dev"

const help = `tally version                 print this build's version
tally serve                   collect on a schedule, export, and serve the board (the default)
tally ship                    post this machine's agent usage to tally, every minute (TALLY_URL, TALLY_TOKEN_FILE)
tally ship once               one round, then stop
tally ship reset              withdraw everything this machine posted and forget its place (stop the shipper first)
tally ship cost <run> [since]  print what one agent run cost and how long it worked (from since), as a Vantage run record holds them
tally burn --model <m> --tokens <n> [--runs <n>] [--json]
                              what a job takes of each Claude limit window; --input, --output, --cache-read, and
                              --cache-write give the split in place of --tokens, and --run <run> names one of
                              this machine's runs in place of a model
tally ` + "`check`, `login`, `logout`" + `: the subscriptions collector's commands, as usage-probe had them:
` + subscriptions.Help

func main() {
	log := telemetry.NewLogger(os.Stdout, collect.Service, version, slog.LevelInfo)
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	args := os.Args[1:]
	if len(args) == 1 && args[0] == "version" {
		fmt.Println(version)
		return
	}
	if len(args) >= 1 && args[0] == "ship" {
		if err := runShip(ctx, log, args[1:]); err != nil {
			log.Error("tally ship stopped", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(args) >= 1 && args[0] == "burn" {
		if err := runBurn(ctx, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "tally burn:", err)
			os.Exit(1)
		}
		return
	}
	if err := subscriptions.EnsureHome(); err != nil {
		log.Error("tally stopped", "error", err)
		os.Exit(1)
	}
	var err error
	switch {
	case len(args) == 0 || (len(args) == 1 && args[0] == "serve"):
		err = run(ctx, log)
	case len(args) == 1 && args[0] == "check":
		err = subscriptions.Check(ctx, subscriptions.Root())
	case len(args) == 3 && args[0] == "login":
		err = subscriptions.Login(ctx, subscriptions.Root(), args[1], args[2])
	case len(args) == 3 && args[0] == "logout":
		err = subscriptions.Logout(subscriptions.Root(), args[1], args[2])
	default:
		fmt.Fprintln(os.Stderr, help)
		os.Exit(2)
	}
	if err != nil {
		log.Error("tally stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	shutdownTelemetry, err := telemetry.Setup(ctx, collect.Service, version)
	if err != nil {
		return err
	}
	inst, err := collect.NewInstruments()
	if err != nil {
		return err
	}

	var collectors []collect.Collector
	var sources estate.Sources
	k8s, err := kubernetes.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if k8s != nil {
		collectors = append(collectors, k8s)
		sources.Workloads = k8s.Latest
	}
	pw, err := power.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if pw != nil {
		collectors = append(collectors, pw)
		sources.Power = pw.Latest
	}
	az, err := azure.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if az != nil {
		collectors = append(collectors, az)
		sources.Cloud = az.Latest
	}
	ai, err := aispend.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if ai != nil {
		collectors = append(collectors, ai)
		sources.AI = ai.Latest
	}
	if subs := subscriptions.FromEnv(); subs != nil {
		collectors = append(collectors, subs)
	}
	mc, err := machines.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if mc != nil {
		collectors = append(collectors, mc)
		sources.Machines = mc.Latest
	}
	ad, err := advisor.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if ad != nil {
		collectors = append(collectors, ad)
		sources.Advisor = ad.Latest
	}
	bl, err := billed.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if bl != nil {
		collectors = append(collectors, bl)
		sources.Billed = bl.Latest
	}
	rn, err := runners.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if rn != nil {
		collectors = append(collectors, rn)
		sources.Runners = rn.Latest
	}
	gh, err := actions.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if gh != nil {
		collectors = append(collectors, gh)
		sources.Actions = gh.Latest
	}
	ag, err := agents.FromEnv(log, inst)
	if err != nil {
		return err
	}
	if ag != nil {
		collectors = append(collectors, ag)
		sources.Agents = ag.Spend
		sources.Shipped = ag.Shipped
		sources.Prices = ag.Prices
	}
	var runStore vantage.Store
	if ag != nil {
		runStore = ag.Store()
	}
	vt, err := vantage.FromEnv(log, inst, runStore)
	if err != nil {
		return err
	}
	if vt != nil {
		collectors = append(collectors, vt)
	}
	zone, err := collect.Zone()
	if err != nil {
		return err
	}
	sources.Zone = zone
	gw, err := gateway.FromEnv(log, inst, zone)
	if err != nil {
		return err
	}
	if gw != nil {
		collectors = append(collectors, gw)
		sources.Gateway = gw.Latest
	}
	if v := os.Getenv("CLUSTER_HOSTS"); v != "" {
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				sources.ClusterHosts = append(sources.ClusterHosts, h)
			}
		}
	}
	if err := estate.Register(sources); err != nil {
		return err
	}
	if w := catalog.FromEnv(log, inst, sources); w != nil {
		collectors = append(collectors, w)
	}
	var enroller intune.Enroller
	if ag != nil {
		enroller = ag
	}
	enrolled, err := intune.FromEnv(log, inst, enroller)
	if err != nil {
		return err
	}
	if enrolled != nil {
		collectors = append(collectors, enrolled)
	}
	uses, err := catalog.UsesFromEnv(log, inst, ag)
	if err != nil {
		return err
	}
	if uses != nil {
		collectors = append(collectors, uses)
	}
	var ledgerAnswers *ledger.Answers
	var clouds []ledger.Source
	details, err := azure.DetailsFromEnv(log, inst)
	if err != nil {
		return err
	}
	if details != nil {
		clouds = append(clouds, details)
	}
	costCatalog, err := catalog.CostsFromEnv(log, inst)
	if err != nil {
		return err
	}
	costs, err := cost.FromEnv(ctx, log, inst, clouds, costCatalog)
	if err != nil {
		return err
	}
	var explainer *explain.Explainer
	if costs != nil {
		collectors = append(collectors, costs)
		ledgerAnswers = &ledger.Answers{Store: costs.Store()}
		explainer = &explain.Explainer{Answers: ledgerAnswers}
		if costCatalog != nil {
			ledgerAnswers.Catalog = costCatalog
			explainer.Watch = costCatalog
		}
		if record := explain.AnnalsFromEnv(log, inst); record != nil {
			explainer.Record = record
		}
		if ad != nil {
			explainer.Advice = func() []explain.Advice {
				snap := ad.Latest()
				if snap == nil {
					return nil
				}
				out := make([]explain.Advice, 0, len(snap.Advice))
				for _, a := range snap.Advice {
					out = append(out, explain.Advice{Resource: a.Resource, Kind: a.Kind, Change: a.Change, From: a.From, To: a.To, SavingsPerYear: a.SavingsPerYear, Currency: a.Currency})
				}
				return out
			}
		}
	}
	costTokens, err := server.ParseReaders("COST_TOKENS", os.Getenv("COST_TOKENS"))
	if err != nil {
		return err
	}
	gatewayTokens, err := server.ParseReaders("GATEWAY_TOKENS", os.Getenv("GATEWAY_TOKENS"))
	if err != nil {
		return err
	}
	runTokens, err := server.ParseReaders("RUN_TOKENS", os.Getenv("RUN_TOKENS"))
	if err != nil {
		return err
	}
	var prom *promapi.Client
	if base := os.Getenv("PROMETHEUS_URL"); base != "" {
		if prom, err = azure.Prometheus(base); err != nil {
			return err
		}
	}
	if ag != nil && prom != nil {
		collectors = append(collectors, agents.NewQuotas(ag.Store(), prom, log))
	}
	names := make([]string, 0, len(collectors))
	for _, c := range collectors {
		names = append(names, c.Name())
	}
	inst.Start(ctx, log, collectors)
	relay, err := faro.NewRelay(faro.Config{Service: collect.Service, Version: version, URL: os.Getenv("FARO_URL"), Key: os.Getenv("FARO_API_KEY")}, log)
	if err != nil {
		return err
	}
	var devices http.Handler
	if ag != nil {
		if devices, err = tender.FromEnv(ag.Store(), ag.Owner, log); err != nil {
			return err
		}
	} else if os.Getenv("DEVICE_CA_FILE") != "" {
		return errors.New("DEVICE_CA_FILE: devices report agent work, which needs AGENTS_DB")
	}
	srv, err := server.New(server.Config{AddressHeader: os.Getenv("CLIENT_ADDRESS_HEADER"), Role: os.Getenv("REQUIRED_ROLE"), Prometheus: prom, Version: version, Agents: ag, Devices: devices, DetailRole: os.Getenv("DETAIL_ROLE"), AdminRole: os.Getenv("ADMIN_ROLE"), Zone: zone, Ledger: ledgerAnswers, Explain: explainer, CostTokens: costTokens, GatewayTokens: gatewayTokens, RunTokens: runTokens}, sources, inst, relay, log)
	if err != nil {
		return err
	}

	listeners := []struct {
		name, addr string
		handler    http.Handler
	}{
		{"session", env("SESSION_ADDR", ":8080"), telemetry.Handler(srv.Session(), "session")},
		{"api", env("API_ADDR", ":8081"), telemetry.Handler(srv.API(), "api")},
	}
	errs := make(chan error, len(listeners))
	servers := make([]*http.Server, 0, len(listeners))
	for _, l := range listeners {
		hs := &http.Server{Addr: l.addr, Handler: l.handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, hs)
		go func() {
			if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("%s port: %w", l.name, err)
			}
		}()
	}
	log.Info("tally started", "collectors", strings.Join(names, ","), "session", listeners[0].addr, "api", listeners[1].addr)

	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	log.Info("tally stopping")
	done, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, hs := range servers {
		_ = hs.Shutdown(done)
	}
	return errors.Join(err, shutdownTelemetry(done))
}

// runShip is `tally ship`: this machine's shipper, every minute or once.
func runShip(ctx context.Context, log *slog.Logger, args []string) error {
	if (len(args) == 2 || len(args) == 3) && args[0] == "cost" {
		since := ""
		if len(args) == 3 {
			since = args[2]
		}
		return shipCost(ctx, args[1], since)
	}
	if len(args) > 1 || (len(args) == 1 && args[0] != "once" && args[0] != "reset") {
		fmt.Fprintln(os.Stderr, help)
		os.Exit(2)
	}
	cfg, err := ship.FromEnv()
	if err != nil {
		return err
	}
	s, err := ship.New(cfg, log)
	if err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "reset" {
		return s.Reset(ctx)
	}
	log.Info("tally ship started", "url", cfg.URL, "claude", cfg.Claude, "t3", cfg.T3, "route", cfg.Route, "every", cfg.Every.String())
	if len(args) == 1 {
		return s.Round(ctx)
	}
	self, err := os.Executable()
	if err != nil {
		return s.Run(ctx, nil)
	}
	err = s.Run(ctx, ship.Newer(self))
	if errors.Is(err, ship.ErrNewer) {
		log.Info("tally ship starts its new build", "was", version)
		return ship.Again(self)
	}
	return err
}

// shipCost is `tally ship cost <run> [since]`: the run's cost and its busy time as one JSON line on
// stdout, and nothing else there, since a Vantage bridge reads it whole.
func shipCost(ctx context.Context, run, since string) error {
	base, token, err := client.CostConfig()
	if err != nil {
		return err
	}
	c, err := client.Cost(ctx, base, token, run, since)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(c)
}

// runBurn is `tally burn`: what a job takes of each Claude limit window, as
// this machine's tally answers it.
func runBurn(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("burn", flag.ContinueOnError)
	q := url.Values{}
	for name, usage := range map[string]string{
		"model":       "the model, such as claude-sonnet-5-5",
		"tokens":      "the job's tokens as a total",
		"input":       "fresh input tokens",
		"output":      "output tokens",
		"cache-read":  "cache-read tokens",
		"cache-write": "cache-write tokens",
		"run":         "one of this machine's runs, in place of a model",
		"runs":        "how many times the job runs",
	} {
		fs.Func(name, usage, func(v string) error {
			q.Set(strings.ReplaceAll(name, "-", "_"), v)
			return nil
		})
	}
	asJSON := fs.Bool("json", false, "print the answer as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected %q", fs.Arg(0))
	}
	base, token, err := client.CostConfig()
	if err != nil {
		return err
	}
	a, err := client.Burn(ctx, base, token, q)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(a)
	}
	client.WriteBurn(os.Stdout, a)
	return nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
