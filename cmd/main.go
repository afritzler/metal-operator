// SPDX-FileCopyrightText: 2024 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/ironcore-dev/controller-utils/conditionutils"
	migrationutils "github.com/ironcore-dev/controller-utils/migration"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/ironcore-dev/metal-operator/internal/cmd/dns"
	webhookv1alpha1 "github.com/ironcore-dev/metal-operator/internal/webhook/v1alpha1"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/yaml"

	"github.com/ironcore-dev/metal-operator/bmc"

	metalv1alpha1 "github.com/ironcore-dev/metal-operator/api/v1alpha1"
	"github.com/ironcore-dev/metal-operator/internal/api/macdb"
	"github.com/ironcore-dev/metal-operator/internal/controller"
	metalmetrics "github.com/ironcore-dev/metal-operator/internal/metrics"
	"github.com/ironcore-dev/metal-operator/internal/migration"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(metalv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() { // nolint: gocyclo
	var (
		metricsAddr                        string
		metricsCertPath                    string
		metricsCertName                    string
		metricsCertKey                     string
		webhookCertPath                    string
		webhookCertName                    string
		webhookCertKey                     string
		enableLeaderElection               bool
		probeAddr                          string
		secureMetrics                      bool
		enableHTTP2                        bool
		macPrefixesFile                    string
		insecure                           bool
		protocol                           string
		skipCertValidation                 bool
		managerNamespace                   string
		webhookPort                        int
		enforcePowerOff                    bool
		watchFilter                        string
		serverResyncInterval               time.Duration
		maintenanceResyncInterval          time.Duration
		powerPollingInterval               time.Duration
		powerPollingTimeout                time.Duration
		resourcePollingInterval            time.Duration
		resourcePollingTimeout             time.Duration
		bmcFailureResetDelay               time.Duration
		bmcResetResyncInterval             time.Duration
		bmcResetWaitingInterval            time.Duration
		sshResetTimeout                    time.Duration
		serverMaxConcurrentReconciles      int
		serverClaimMaxConcurrentReconciles int
		dnsRecordTemplatePath              string
		defaultFailedAutoRetryCount        int
		skipMigrations                     bool
		bmcAuthMode                        string
		bmcSessionCacheTTL                 time.Duration
		discoveryTimeout                   time.Duration
	)

	flag.IntVar(&serverMaxConcurrentReconciles, "server-max-concurrent-reconciles", 5,
		"The maximum number of concurrent Server reconciles.")
	flag.IntVar(&serverClaimMaxConcurrentReconciles, "server-claim-max-concurrent-reconciles", 5,
		"The maximum number of concurrent ServerClaim reconciles.")
	flag.DurationVar(&discoveryTimeout, "discovery-timeout", 30*time.Minute, "Timeout for discovery boot")
	flag.DurationVar(&resourcePollingInterval, "resource-polling-interval", 5*time.Second,
		"Interval between polling resources")
	flag.DurationVar(&resourcePollingTimeout, "resource-polling-timeout", 2*time.Minute, "Timeout for polling resources")
	flag.DurationVar(&powerPollingInterval, "power-polling-interval", 5*time.Second,
		"Interval between polling power state")
	flag.DurationVar(&powerPollingTimeout, "power-polling-timeout", 2*time.Minute, "Timeout for polling power state")
	flag.DurationVar(&serverResyncInterval, "server-resync-interval", 2*time.Minute,
		"Defines the interval at which the server is polled.")
	flag.DurationVar(&bmcFailureResetDelay, "bmc-failure-reset-delay", 0,
		"Reset the BMC after this duration of consecutive failures. 0 to disable.")
	flag.DurationVar(&bmcResetResyncInterval, "bmc-reset-resync-interval", 2*time.Minute,
		"Defines the interval at which the bmc is polled when bmc reset is in-progress.")
	flag.DurationVar(&bmcResetWaitingInterval, "bmc-reset-waiting-interval", 2*time.Minute,
		"Defines the duration which the bmc waits before reconciling again when bmc has been reset.")
	flag.DurationVar(&sshResetTimeout, "ssh-reset-timeout", 2*time.Minute,
		"Timeout for SSH reset operations.")
	flag.DurationVar(&maintenanceResyncInterval, "maintenance-resync-interval", 2*time.Minute,
		"Defines the interval at which the CRD performing maintenance is polled during server maintenance task.")
	flag.StringVar(&managerNamespace, "manager-namespace", "default", "Namespace the manager is running in.")
	flag.BoolVar(&insecure, "insecure", true, "Deprecated: Use --protocol and --skip-cert-validation instead")
	flag.StringVar(&protocol, "protocol", "",
		"Protocol to use for BMC connections: 'http' or 'https'. "+
			"If not set, defaults based on --insecure flag for compatibility")
	flag.BoolVar(&skipCertValidation, "skip-cert-validation", false, "Skip TLS certificate validation when using HTTPS")
	flag.StringVar(&macPrefixesFile, "mac-prefixes-file", "", "Location of the MAC prefixes file.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enforcePowerOff, "enforce-power-off", false,
		"Enforce the power off of a Server when graceful shutdown fails.")
	flag.StringVar(&watchFilter, "watch-filter", "",
		"Watch filter value selecting the resources this instance owns. Only resources labeled "+
			""+metalv1alpha1.WatchFilterLabel+"=<value> are watched and reconciled. If empty, only resources without "+
			"the label are handled.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "The port to use for webhook server.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set the metrics endpoint is served securely")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&dnsRecordTemplatePath, "dns-record-template-path", "",
		"Path to the DNS record template file used for creating DNS records for Servers.")
	flag.IntVar(&defaultFailedAutoRetryCount, "default-failed-auto-retry-count", 0,
		"The default number of auto retries for a CRD when it fails. 0 for no retries.")
	flag.BoolVar(&skipMigrations, "skip-migrations", false, "Whether to skip any migration before start or not.")
	flag.StringVar(&bmcAuthMode, "bmc-auth-mode", "basic",
		"Authentication mode for Redfish BMC connections. "+
			"'basic': HTTP Basic Auth on every request (default). "+
			"'session-cache': reuse Redfish session tokens across reconciles (requires --bmc-session-cache-ttl).")
	flag.DurationVar(&bmcSessionCacheTTL, "bmc-session-cache-ttl", 25*time.Minute,
		"Maximum idle TTL for cached Redfish session tokens (used with --bmc-auth-mode=session-cache). "+
			"The effective TTL is min(this value, BMC-advertised SessionTimeout) — the BMC is queried "+
			"on each cache miss and its SessionTimeout caps the value automatically. "+
			"Sessions are deleted on clean shutdown; an unclean exit (OOM kill, eviction) may leave "+
			"orphaned sessions on the BMC until the BMC-side timeout expires. "+
			"Must be positive.")

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// Handle protocol and TLS certificate validation flags with backward compatibility
	var effectiveProtocol metalv1alpha1.ProtocolScheme
	var effectiveSkipCert bool

	if protocol != "" {
		// New flag takes precedence
		switch protocol {
		case "http":
			effectiveProtocol = metalv1alpha1.HTTPProtocolScheme
		case "https":
			effectiveProtocol = metalv1alpha1.HTTPSProtocolScheme
		default:
			setupLog.Error(nil, "Invalid protocol value. Must be 'http' or 'https'", "protocol", protocol)
			os.Exit(1)
		}
		effectiveSkipCert = skipCertValidation
	} else {
		// Backward compatibility: use insecure flag
		if insecure {
			effectiveProtocol = metalv1alpha1.HTTPProtocolScheme
			effectiveSkipCert = true // HTTP doesn't use TLS anyway
			setupLog.Info("Using deprecated --insecure flag. Please migrate to --protocol=http")
		} else {
			effectiveProtocol = metalv1alpha1.HTTPSProtocolScheme
			// Legacy behavior: insecure=false still skipped cert validation
			effectiveSkipCert = true
			setupLog.Info("Using deprecated --insecure=false flag. " +
				"Please migrate to --protocol=https --skip-cert-validation=false for secure connections")
		}
	}

	if effectiveSkipCert && effectiveProtocol == metalv1alpha1.HTTPSProtocolScheme {
		setupLog.Info("WARNING: TLS certificate verification is disabled. This is not recommended for production")
	}

	dnsRecordTemplate := ""

	if dnsRecordTemplatePath != "" {
		var err error
		dnsRecordTemplate, err = dns.LoadTemplate(dnsRecordTemplatePath)
		if err != nil {
			setupLog.Error(err, "unable to load DNS record template")
			os.Exit(1)
		}
	}

	// Load MACAddress DB
	macPRefixes := &macdb.MacPrefixes{}
	if macPrefixesFile != "" {
		macPrefixesData, err := os.ReadFile(macPrefixesFile) // #nosec G304 -- Explicitly configured by --mac-prefixes-file.
		if err != nil {
			setupLog.Error(err, "unable to read MACAddress DB")
			os.Exit(1)
		}
		if err := yaml.Unmarshal(macPrefixesData, macPRefixes); err != nil {
			setupLog.Error(err, "failed to unmarshal the MAC prefixes file")
			os.Exit(1)
		}
	}

	if defaultFailedAutoRetryCount < 0 || defaultFailedAutoRetryCount > math.MaxInt32 {
		setupLog.Error(nil, "--default-failed-auto-retry-count can not be negative value or greater than int32 max value")
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancelation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	tlsOpts := []func(*tls.Config){}

	// Create watchers for metrics and webhooks certificates
	var metricsCertWatcher, webhookCertWatcher *certwatcher.CertWatcher

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		var err error
		webhookCertWatcher, err = certwatcher.New(
			filepath.Join(webhookCertPath, webhookCertName),
			filepath.Join(webhookCertPath, webhookCertKey),
		)
		if err != nil {
			setupLog.Error(err, "Failed to initialize webhook certificate watcher")
			os.Exit(1)
		}

		webhookTLSOpts = append(webhookTLSOpts, func(config *tls.Config) {
			config.GetCertificate = webhookCertWatcher.GetCertificate
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{
		Port:    webhookPort,
		TLSOpts: webhookTLSOpts,
	})

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		var err error
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(metricsCertPath, metricsCertName),
			filepath.Join(metricsCertPath, metricsCertKey),
		)
		if err != nil {
			setupLog.Error(err, "to initialize metrics certificate watcher", "error", err)
			os.Exit(1)
		}

		metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
			config.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}

	watchFilterSelector, err := metalv1alpha1.WatchFilterSelector(watchFilter)
	if err != nil {
		setupLog.Error(err, "Invalid watch filter value", "watchFilter", watchFilter)
		os.Exit(1)
	}
	leaderElectionID := "f26702e4.ironcore.dev"
	if watchFilter != "" {
		setupLog.Info("Running with watch filter", "watchFilter", watchFilter)
		leaderElectionID = fmt.Sprintf("%s-%s", watchFilter, leaderElectionID)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cache.Options{DefaultLabelSelector: watchFilterSelector},
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		// The election ID is prefixed with the watch filter value so that
		// instances owning different filters do not compete for the same lease.
		LeaderElectionID: leaderElectionID,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// Register custom Prometheus metrics collector for server states
	serverCollector := metalmetrics.NewServerStateCollector(mgr.GetClient())
	ctrlmetrics.Registry.MustRegister(serverCollector)
	setupLog.Info("Registered custom server metrics collector")

	if !skipMigrations {
		migrator := migrationutils.NewMigrator()
		if err := migrator.Add(&migration.ServerBMCOwnerReferenceMigration{Client: mgr.GetClient()}); err != nil {
			setupLog.Error(err, "Failed to add Server BMC owner reference migration")
			os.Exit(1)
		}
		if err := migrator.Add(&migration.EndpointOwnerReferenceMigration{Client: mgr.GetClient()}); err != nil {
			setupLog.Error(err, "Failed to add Endpoint owner reference migration")
			os.Exit(1)
		}
		if err := mgr.Add(migrator); err != nil {
			setupLog.Error(err, "Failed to add migrator to manager")
			os.Exit(1)
		}
		mgr = migrationutils.WrapManager(migrator, mgr)
	}

	var sessionCache *bmc.SessionCache
	var bmcDialer bmc.Dialer = bmc.DirectDialer{}
	switch bmcAuthMode {
	case "session-cache":
		if bmcSessionCacheTTL <= 0 {
			setupLog.Error(nil, "BMC session cache TTL must be positive", "flag", "--bmc-session-cache-ttl")
			os.Exit(1)
		}
		sessionCache, err = bmc.NewSessionCache(bmcSessionCacheTTL)
		if err != nil {
			setupLog.Error(err, "Failed to create session cache")
			os.Exit(1)
		}
		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			<-ctx.Done()
			sessionCache.Close()
			return nil
		})); err != nil {
			setupLog.Error(err, "Failed to register session cache shutdown")
			os.Exit(1)
		}
		bmcDialer = bmc.NewSessionDialer(sessionCache)
		setupLog.Info("Redfish session cache enabled", "ttl", bmcSessionCacheTTL)
	case "basic", "":
		// default: basic auth, no session cache
	default:
		setupLog.Error(nil, "Invalid --bmc-auth-mode value. Must be 'basic' or 'session-cache'", "value", bmcAuthMode)
		os.Exit(1)
	}

	bmcBaseOptions := bmc.Options{
		PowerPollingInterval:    powerPollingInterval,
		PowerPollingTimeout:     powerPollingTimeout,
		ResourcePollingInterval: resourcePollingInterval,
		ResourcePollingTimeout:  resourcePollingTimeout,
	}

	if err = (&controller.EndpointReconciler{
		Client:             mgr.GetClient(),
		Scheme:             mgr.GetScheme(),
		MACPrefixes:        macPRefixes,
		DefaultProtocol:    effectiveProtocol,
		SkipCertValidation: effectiveSkipCert,
		BMCOptions:         bmcBaseOptions,
		Dialer:             bmcDialer,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "endpoint")
		os.Exit(1)
	}
	if err = (&controller.BMCSecretReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "bmcsecret")
		os.Exit(1)
	}
	if err = (&controller.BMCReconciler{
		Client:                 mgr.GetClient(),
		Scheme:                 mgr.GetScheme(),
		DefaultProtocol:        effectiveProtocol,
		SkipCertValidation:     effectiveSkipCert,
		BMCFailureResetDelay:   bmcFailureResetDelay,
		BMCResetWaitTime:       bmcResetWaitingInterval,
		BMCClientRetryInterval: bmcResetResyncInterval,
		ManagerNamespace:       managerNamespace,
		DNSRecordTemplate:      dnsRecordTemplate,
		Conditions:             conditionutils.NewAccessor(conditionutils.AccessorOptions{}),
		SSHResetTimeout:        sshResetTimeout,
		BMCOptions:             bmcBaseOptions,
		Dialer:                 bmcDialer,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "bmc")
		os.Exit(1)
	}
	if err = (&controller.ServerReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Recorder:                mgr.GetEventRecorder("server-controller"),
		DefaultProtocol:         effectiveProtocol,
		SkipCertValidation:      effectiveSkipCert,
		ManagerNamespace:        managerNamespace,
		ResyncInterval:          serverResyncInterval,
		EnforcePowerOff:         enforcePowerOff,
		MaxConcurrentReconciles: serverMaxConcurrentReconciles,
		Conditions:              conditionutils.NewAccessor(conditionutils.AccessorOptions{}),
		BMCOptions:              bmcBaseOptions,
		Dialer:                  bmcDialer,
		DiscoveryTimeout:        discoveryTimeout,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "server")
		os.Exit(1)
	}
	if err = (&controller.ServerBootConfigurationReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "serverbootconfiguration")
		os.Exit(1)
	}
	if err = (&controller.ServerClaimReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		MaxConcurrentReconciles: serverClaimMaxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "serverclaim")
		os.Exit(1)
	}
	if err = (&controller.ServerClaimSchedulerReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		MaxConcurrentReconciles: serverClaimMaxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "serverclaimscheduler")
		os.Exit(1)
	}
	if err := (&controller.ServerReadinessRuleReconciler{
		Client: mgr.GetClient(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "serverreadinessrule")
		os.Exit(1)
	}
	if err := (&controller.ServerReadinessRuleServerReconciler{
		Client: mgr.GetClient(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "serverreadinessruleserver")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupEndpointWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "endpoint")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupBMCSecretWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "bmcsecret")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupServerWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "server")
			os.Exit(1)
		}
	}
	// nolint:goconst
	// nolint:goconst

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
			setupLog.Error(err, "Failed to set up webhook ready check")
			os.Exit(1)
		}
	}

	ctx := ctrl.SetupSignalHandler()
	if err := controller.RegisterIndexFields(ctx, mgr.GetFieldIndexer()); err != nil {
		setupLog.Error(err, "unable to register field indexers")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
