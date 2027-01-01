// @title           LabBank - S6-RCN Reconciliation & Exceptions Service API
// @version         1.0.0
// @description     Official OpenAPI Specification for LabBank Reconciliation & Exceptions Service (S6-RCN).
// @contact.name    reza.shalchian
// @contact.email   rezammh823@gmail.com
// @host            localhost:8086
// @BasePath        /
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
	_ "time/tzdata" // Asia/Tehran must resolve inside the scratch image (GEN-05)

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
	"example.com/softwarelab/starter/internal/httpapi"
	"example.com/softwarelab/starter/internal/logging"
	"example.com/softwarelab/starter/internal/metrics"
	"example.com/softwarelab/starter/internal/migrations"
	"example.com/softwarelab/starter/internal/scheduler"
	"example.com/softwarelab/starter/internal/store"
	"example.com/softwarelab/starter/internal/tracing"
	_ "github.com/lib/pq"
)

func main() {
	cfg := config.Load()

	dsn := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(cfg.DBUser, cfg.DBPassword),
		Host:     net.JoinHostPort(cfg.DBHost, cfg.DBPort),
		Path:     "/" + cfg.DBName,
		RawQuery: url.Values{"sslmode": {cfg.DBSSLMode}, "timezone": {"UTC"}}.Encode(),
	}
	db, err := sql.Open("postgres", dsn.String())
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	s2Client := clients.NewS2Client(clients.S2ClientConfig{
		BaseURL:   cfg.S2BaseURL,
		Timeout:   time.Duration(cfg.LedgerTimeoutMs) * time.Millisecond,
		ReadToken: cfg.S2ServiceToken,

		ReverseTimeout: time.Duration(cfg.ReverseTimeoutMs) * time.Millisecond,
		ReverseToken:   cfg.S2ReverseToken,
	})
	s3Client := clients.NewS3Client(clients.S3ClientConfig{
		BaseURL: cfg.S3BaseURL,
		Timeout: time.Duration(cfg.PaymentTimeoutMs) * time.Millisecond,
		Token:   cfg.S3ServiceToken,
	})
	s5Client := clients.NewS5Client(clients.S5ClientConfig{
		BaseURL: cfg.S5BaseURL,
		Timeout: time.Duration(cfg.SettlementTimeoutMs) * time.Millisecond,
		Token:   cfg.S5ServiceToken,
	})

	authenticator, err := auth.NewAuthenticator(cfg)
	if err != nil {
		log.Fatalf("invalid credential configuration: %v", err)
	}
	if cfg.Operators == "" {
		logging.LogJSON("WARN", cfg.ServiceName, "", "RCN_OPERATORS is empty: every operator endpoint answers 401", nil)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()

	shutdownTracing, err := tracing.Init(bgCtx, cfg.ServiceName)
	if err != nil {
		logging.LogJSON("WARN", cfg.ServiceName, "", fmt.Sprintf("OpenTelemetry tracing init failed, continuing without exporter: %v", err), nil)
	} else {
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = shutdownTracing(shutCtx)
		}()
	}

	if err := migrations.Run(bgCtx, db); err != nil {
		logging.LogJSON("WARN", cfg.ServiceName, "", fmt.Sprintf("DB migration failed, retrying in background: %v", err), nil)
		go func() {
			for {
				select {
				case <-bgCtx.Done():
					return
				case <-time.After(3 * time.Second):
					if err := migrations.Run(bgCtx, db); err == nil {
						logging.LogJSON("INFO", cfg.ServiceName, "", "Database migrations applied", nil)
						return
					}
				}
			}
		}()
	} else {
		logging.LogJSON("INFO", cfg.ServiceName, "", "Database migrations applied", nil)
	}

	go store.StartHousekeeping(bgCtx, db)

	if cfg.RabbitMQURL != "" {
		publisher := store.NewRabbitMQPublisher(cfg.RabbitMQURL)
		defer func() { _ = publisher.Close() }()
		relay := store.NewOutboxRelay(db, publisher, time.Duration(cfg.OutboxPollIntervalMs)*time.Millisecond, cfg.ServiceName)
		go relay.Start(bgCtx)
		logging.LogJSON("INFO", cfg.ServiceName, "", "Transactional Outbox relay started", map[string]any{
			"exchange":         store.LabBankEventsExchange,
			"poll_interval_ms": cfg.OutboxPollIntervalMs,
		})
	}

	srv := httpapi.NewServer(cfg, db, s2Client, s3Client, s5Client, authenticator)

	if cfg.NightlyEnabled {
		sched := scheduler.New(db, cfg.ServiceName, cfg.NightlyHourTehran, cfg.NightlyMinuteTehran,
			func(ctx context.Context, cid string, fromTime, toTime time.Time, scope string) error {
				_, _, _, err := srv.ExecuteReconciliationRun(ctx, cid, fromTime, toTime, scope, "", "")
				return err
			})
		go sched.Start(bgCtx)
	}

	if addr := os.Getenv("PPROF_ADDR"); addr != "" {
		go metrics.StartPprof(addr)
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	logging.LogJSON("INFO", cfg.ServiceName, "", fmt.Sprintf("Service %s starting on %s", cfg.ServiceName, cfg.ListenAddr), nil)
	log.Fatal(httpServer.ListenAndServe())
}
