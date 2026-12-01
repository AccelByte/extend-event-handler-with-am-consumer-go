// Copyright (c) 2025-2026 AccelByte Inc. All Rights Reserved.
// This is licensed software from AccelByte Inc, for limitations
// and restrictions contact your company contract manager.

package main

import (
	"context"
	"extend-async-messaging/pkg/common"
	"extend-async-messaging/pkg/observability"
	"extend-async-messaging/pkg/service"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/logging"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	pb "extend-async-messaging/pkg/pb/async_messaging"

	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/factory"
	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/repository"
	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/service/cloudsave"

	abIam "github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/service/iam"
	sdkAuth "github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/utils/auth"
	prometheusGrpc "github.com/grpc-ecosystem/go-grpc-prometheus"
	prometheusCollectors "github.com/prometheus/client_golang/prometheus/collectors"
)

const (
	metricsEndpoint = "/metrics"
	metricsPort     = 8080
	grpcServerPort  = 6565
)

var (
	serviceName = "extend-app-event-handler-consumer"
	appVersion  = common.GetEnv("APP_VERSION", "dev")
	logLevelStr = common.GetEnv("LOG_LEVEL", "info")
	logFormat   = common.GetEnv("LOG_FORMAT", "json")
)

func main() {
	logger := observability.InitLogging(logFormat, logLevelStr)

	logger.Info("starting app server..")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loggingOptions := []logging.Option{
		logging.WithLogOnEvents(logging.StartCall, logging.FinishCall),
		logging.WithLevels(logging.DefaultClientCodeToLevel),
		logging.WithDurationField(logging.DurationToDurationField),
	}
	unaryServerInterceptors := []grpc.UnaryServerInterceptor{
		prometheusGrpc.UnaryServerInterceptor,
		logging.UnaryServerInterceptor(common.InterceptorLogger(logger), loggingOptions...),
	}
	streamServerInterceptors := []grpc.StreamServerInterceptor{
		prometheusGrpc.StreamServerInterceptor,
		logging.StreamServerInterceptor(common.InterceptorLogger(logger), loggingOptions...),
	}

	// Preparing the IAM authorization
	var tokenRepo repository.TokenRepository = sdkAuth.DefaultTokenRepositoryImpl()
	var configRepo repository.ConfigRepository = sdkAuth.DefaultConfigRepositoryImpl()
	var refreshRepo repository.RefreshTokenRepository = &sdkAuth.RefreshTokenImpl{AutoRefresh: true, RefreshRate: 0.8}

	// Create gRPC Server
	s := grpc.NewServer(
		// Health checks and reflection are not traced: infrastructure and tools call them constantly,
		// and they say nothing about the requests the app serves.
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithFilter(filters.None(
			filters.HealthCheck(),
			filters.ServicePrefix("grpc.reflection."),
		)))),
		grpc.ChainUnaryInterceptor(unaryServerInterceptors...),
		grpc.ChainStreamInterceptor(streamServerInterceptors...),
	)

	// Set up tracing. Observability never blocks boot: InitTracing starts the app normally with
	// tracing disabled when no OTLP endpoint is configured.
	// service.name is OTEL_SERVICE_NAME verbatim, so every language reports the same name for the
	// same app. The Extend platform sets it to the app name.
	if val := common.GetEnv("OTEL_SERVICE_NAME", ""); val != "" {
		serviceName = val
	}
	shutdownTracing, err := observability.InitTracing(ctx, serviceName, appVersion, observability.AppTypeEventHandler, common.GetEnv("AB_NAMESPACE", "accelbyte"))
	if err != nil {
		logger.WarnContext(ctx, "tracing disabled", slog.String("error", err.Error()))
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			logger.WarnContext(shutdownCtx, "tracing shutdown failed", slog.String("error", err.Error()))
		}
	}()

	// Trace every outgoing HTTP call globally, including AGS SDK calls.
	http.DefaultTransport = observability.NewTracingRoundTripper()
	// Configure IAM authorization
	oauthService := abIam.OAuth20Service{
		Client:           factory.NewIamClient(configRepo),
		ConfigRepository: configRepo,

		TokenRepository:        tokenRepo,
		RefreshTokenRepository: refreshRepo,
	}
	clientId := configRepo.GetClientId()
	clientSecret := configRepo.GetClientSecret()
	err = oauthService.LoginClient(&clientId, &clientSecret)
	if err != nil {
		logger.Error("Error unable to login using clientId and clientSecret", "error", err)
		os.Exit(1)
	}

	namespace := common.GetEnv("AB_NAMESPACE", "accelbyte")
	storeEnabled := strings.ToLower(common.GetEnv("STORE_MESSAGE_IN_CLOUDSAVE", "false")) == "true"

	// Initialize the AccelByte CloudSave service
	adminGameRecordService := cloudsave.AdminGameRecordService{
		Client:          factory.NewCloudsaveClient(configRepo),
		TokenRepository: tokenRepo,
	}

	// Register Async Messaging Handler
	asyncHandler := service.NewAsyncMessagingHandler(&adminGameRecordService, namespace, storeEnabled)
	pb.RegisterAsyncMessagingConsumerServiceServer(s, asyncHandler)

	// Enable gRPC Reflection
	reflection.Register(s)
	logger.Info("gRPC reflection enabled")

	// Enable gRPC Health GetEventInfo
	grpc_health_v1.RegisterHealthServer(s, health.NewServer())

	prometheusGrpc.Register(s)

	// Register Prometheus Metrics
	prometheusRegistry := prometheus.NewRegistry()
	prometheusRegistry.MustRegister(
		prometheusCollectors.NewGoCollector(),
		prometheusCollectors.NewProcessCollector(prometheusCollectors.ProcessCollectorOpts{}),
		prometheusGrpc.DefaultServerMetrics,
	)

	go func() {
		http.Handle(metricsEndpoint, promhttp.HandlerFor(prometheusRegistry, promhttp.HandlerOpts{}))
		log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", metricsPort), nil))
	}()
	logger.Info("serving prometheus metrics", "port", metricsPort, "endpoint", metricsEndpoint)

	// Start gRPC Server
	logger.Info("starting gRPC server..")
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", grpcServerPort))
	if err != nil {
		logger.Error("failed to listen to tcp", "port", grpcServerPort, "error", err)
		os.Exit(1)
	}
	go func() {
		if err = s.Serve(lis); err != nil {
			logger.Error("failed to run gRPC server", "error", err)
			os.Exit(1)
		}
	}()
	logger.Info("gRPC server started")
	logger.Info("app server started")

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	logger.Info("signal received")
}
