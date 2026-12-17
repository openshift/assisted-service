package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/NYTimes/gziphandler"
	"github.com/go-openapi/runtime"
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/kelseyhightower/envconfig"
	metal3_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/openshift/assisted-image-service/pkg/servers"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/cluster"
	"github.com/openshift/assisted-service/internal/cluster/validations"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/connectivity"
	"github.com/openshift/assisted-service/internal/controller/controllers"
	"github.com/openshift/assisted-service/internal/dns"
	"github.com/openshift/assisted-service/internal/domains"
	"github.com/openshift/assisted-service/internal/events"
	eventsapi "github.com/openshift/assisted-service/internal/events/api"
	"github.com/openshift/assisted-service/internal/feature"
	"github.com/openshift/assisted-service/internal/garbagecollector"
	"github.com/openshift/assisted-service/internal/hardware"
	"github.com/openshift/assisted-service/internal/host"
	"github.com/openshift/assisted-service/internal/host/hostcommands"
	"github.com/openshift/assisted-service/internal/ignition"
	"github.com/openshift/assisted-service/internal/infraenv"
	installcfg "github.com/openshift/assisted-service/internal/installcfg/builder"
	"github.com/openshift/assisted-service/internal/installercache"
	internaljson "github.com/openshift/assisted-service/internal/json"
	"github.com/openshift/assisted-service/internal/manifests"
	manifestsapi "github.com/openshift/assisted-service/internal/manifests/api"
	"github.com/openshift/assisted-service/internal/metrics"
	"github.com/openshift/assisted-service/internal/migrations"
	"github.com/openshift/assisted-service/internal/network"
	"github.com/openshift/assisted-service/internal/oc"
	"github.com/openshift/assisted-service/internal/operators"
	"github.com/openshift/assisted-service/internal/operators/handler"
	"github.com/openshift/assisted-service/internal/provider/registry"
	"github.com/openshift/assisted-service/internal/releasesources"
	"github.com/openshift/assisted-service/internal/spec"
	"github.com/openshift/assisted-service/internal/spoke_k8s_client"
	"github.com/openshift/assisted-service/internal/stream"
	"github.com/openshift/assisted-service/internal/system"
	"github.com/openshift/assisted-service/internal/tlsconfig"
	"github.com/openshift/assisted-service/internal/uploader"
	"github.com/openshift/assisted-service/internal/usage"
	"github.com/openshift/assisted-service/internal/versions"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/app"
	"github.com/openshift/assisted-service/pkg/auth"
	paramctx "github.com/openshift/assisted-service/pkg/context"
	dbPkg "github.com/openshift/assisted-service/pkg/db"
	"github.com/openshift/assisted-service/pkg/db/slowquery"
	"github.com/openshift/assisted-service/pkg/executer"
	"github.com/openshift/assisted-service/pkg/generator"
	"github.com/openshift/assisted-service/pkg/k8sclient"
	"github.com/openshift/assisted-service/pkg/leader"
	logconfig "github.com/openshift/assisted-service/pkg/log"
	"github.com/openshift/assisted-service/pkg/mirrorregistries"
	"github.com/openshift/assisted-service/pkg/ocm"
	"github.com/openshift/assisted-service/pkg/requestid"
	"github.com/openshift/assisted-service/pkg/s3wrapper"
	"github.com/openshift/assisted-service/pkg/staticnetworkconfig"
	"github.com/openshift/assisted-service/pkg/thread"
	"github.com/openshift/assisted-service/restapi"
	osclientset "github.com/openshift/client-go/config/clientset/versioned"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

func init() {
	strfmt.MarshalFormat = strfmt.RFC3339Millis
}

const (
	deployment_type_k8s    = "k8s"
	deployment_type_onprem = "onprem"
	deployment_type_ocp    = "ocp"
	storage_filesystem     = "filesystem"
	storage_s3             = "s3"
	hostFSMountDir         = "/host"
)

var Options struct {
	feature.Flags

	Auth                                 auth.Config
	BMConfig                             bminventory.Config
	DBConfig                             dbPkg.Config
	HWValidatorConfig                    hardware.ValidatorCfg
	GeneratorConfig                      generator.Config
	InstructionConfig                    hostcommands.InstructionConfig
	OperatorsConfig                      operators.Options
	GCConfig                             garbagecollector.Config
	ReleaseSourcesConfig                 releasesources.Config
	StaticNetworkConfig                  staticnetworkconfig.Config
	IgnoredOpenshiftVersions             string        `envconfig:"IGNORED_OPENSHIFT_VERSIONS" default:""`
	ClusterStateMonitorInterval          time.Duration `envconfig:"CLUSTER_MONITOR_INTERVAL" default:"10s"`
	ClusterEventsUploaderInterval        time.Duration `envconfig:"CLUSTER_EVENTS_UPLOADER_INTERVAL" default:"15m"`
	EventRateLimits                      string        `envconfig:"EVENT_RATE_LIMITS" default:""`
	S3Config                             s3wrapper.Config
	HostStateMonitorInterval             time.Duration `envconfig:"HOST_MONITOR_INTERVAL" default:"8s"`
	Versions                             versions.Versions
	EnableImageService                   bool          `envconfig:"ENABLE_IMAGE_SERVICE" default:"true"`
	OsImages                             string        `envconfig:"OS_IMAGES" default:""`
	ReleaseImages                        string        `envconfig:"RELEASE_IMAGES" default:""`
	MustGatherImages                     string        `envconfig:"MUST_GATHER_IMAGES" default:""`
	ReleaseImageMirror                   string        `envconfig:"OPENSHIFT_INSTALL_RELEASE_IMAGE_MIRROR" default:""`
	CreateS3Bucket                       bool          `envconfig:"CREATE_S3_BUCKET" default:"false"`
	ImageExpirationInterval              time.Duration `envconfig:"IMAGE_EXPIRATION_INTERVAL" default:"30m"`
	ClusterConfig                        cluster.Config
	DeployTarget                         string `envconfig:"DEPLOY_TARGET" default:"k8s"`
	Storage                              string `envconfig:"STORAGE" default:"s3"`
	OCMConfig                            ocm.Config
	HostConfig                           host.Config
	LogConfig                            logconfig.Config
	LeaderConfig                         leader.Config
	ValidationsConfig                    validations.Config
	ManifestsGeneratorConfig             network.Config
	UploaderConfig                       uploader.Config
	EnableKubeAPI                        bool `envconfig:"ENABLE_KUBE_API" default:"false"`
	InfraEnvConfig                       controllers.InfraEnvConfig
	CheckClusterVersion                  bool          `envconfig:"CHECK_CLUSTER_VERSION" default:"false"`
	DeletionWorkerInterval               time.Duration `envconfig:"DELETION_WORKER_INTERVAL" default:"1h"`
	InfraEnvDeletionWorkerInterval       time.Duration `envconfig:"INFRAENV_DELETION_WORKER_INTERVAL" default:"1h"`
	DeregisterWorkerInterval             time.Duration `envconfig:"DEREGISTER_WORKER_INTERVAL" default:"1h"`
	EnableDeletedUnregisteredGC          bool          `envconfig:"ENABLE_DELETE_UNREGISTER_GC" default:"true"`
	EnableDeregisterInactiveGC           bool          `envconfig:"ENABLE_DEREGISTER_INACTIVE_GC" default:"true"`
	ServeHTTPS                           bool          `envconfig:"SERVE_HTTPS" default:"false"`
	HTTPSKeyFile                         string        `envconfig:"HTTPS_KEY_FILE" default:""`
	HTTPSCertFile                        string        `envconfig:"HTTPS_CERT_FILE" default:""`
	TLSMinVersion                        string        `envconfig:"TLS_MIN_VERSION" default:""`
	TLSCipherSuites                      string        `envconfig:"TLS_CIPHER_SUITES" default:""`
	TLSCurvePreferences                  string        `envconfig:"TLS_CURVE_PREFERENCES" default:""`
	MaxIdleConns                         int           `envconfig:"DB_MAX_IDLE_CONNECTIONS" default:"50"`
	MaxOpenConns                         int           `envconfig:"DB_MAX_OPEN_CONNECTIONS" default:"90"`
	ConnMaxLifetime                      time.Duration `envconfig:"DB_CONNECTIONS_MAX_LIFETIME" default:"30m"`
	DBLogSlowQueries                     bool          `envconfig:"DB_LOG_SLOW_QUERIES" default:"false"`
	DBSlowQueryScopes                    string        `envconfig:"DB_SLOW_QUERY_SCOPES" default:""`
	DBSlowQueryThreshold                 time.Duration `envconfig:"DB_SLOW_QUERY_THRESHOLD" default:"200ms"`
	DBSlowQueryHTTPRoutes                string        `envconfig:"DB_SLOW_QUERY_HTTP_ROUTES" default:""`
	FileSystemUsageThreshold             int           `envconfig:"FILESYSTEM_USAGE_THRESHOLD" default:"80"`
	EnableNotificationStreaming          bool          `envconfig:"ENABLE_EVENT_STREAMING" default:"false"`
	WorkDir                              string        `envconfig:"WORK_DIR" default:"/data/"`
	LivenessValidationTimeout            time.Duration `envconfig:"LIVENESS_VALIDATION_TIMEOUT" default:"5m"`
	ApproveCsrsRequeueDuration           time.Duration `envconfig:"APPROVE_CSRS_REQUEUE_DURATION" default:"1m"`
	HTTPListenPort                       string        `envconfig:"HTTP_LISTEN_PORT" default:""`
	AllowConvergedFlow                   bool          `envconfig:"ALLOW_CONVERGED_FLOW" default:"true"`
	EnableMetal3                         bool          `envconfig:"ENABLE_METAL3" default:"true"`
	PauseProvisionedBMHs                 bool          `envconfig:"PAUSE_PROVISIONED_BMHS" default:"true"`
	StaleProvisioningRemediationEnabled  bool          `envconfig:"STALE_PROVISIONING_REMEDIATION_ENABLED" default:"true"`
	ForceInsecurePolicyJson              bool          `envconfig:"FORCE_INSECURE_POLICY_JSON" default:"false"`
	PreprovisioningImageControllerConfig controllers.PreprovisioningImageControllerConfig
	BMACConfig                           controllers.BMACConfig
	InstallerCacheConfig                 installercache.Config

	// EnableSoftTimeouts is a boolean flag to enable Soft timeouts by assisted installer
	EnableSoftTimeouts bool `envconfig:"ENABLE_SOFT_TIMEOUTS" default:"false"`

	// EnableXattrFallback is a boolean flag to enable en emulated fallback methoid of xattr on systems that do not support xattr.
	EnableXattrFallback bool `envconfig:"ENABLE_XATTR_FALLBACK" default:"true"`

	// SlowClusterMonitorLogThreshold defines the duration after which clusters that take too long to process will be logged
	SlowClusterMonitorLogThreshold time.Duration `envconfig:"SLOW_CLUSTER_MONITOR_LOG_THRESHOLD" default:"1s"`

	// SlowHostMonitorLogThreshold defines the duration after which hosts that take too long to process will be logged
	SlowHostMonitorLogThreshold time.Duration `envconfig:"SLOW_HOST_MONITOR_LOG_THRESHOLD" default:"1s"`
}

func InitLogs(logLevel, logFormat string) *logrus.Logger {
	log := logrus.New()

	log.SetReportCaller(true)

	//set log format according to configuration
	log.Info("Setting log format: ", logFormat)
	if logFormat == logconfig.LogFormatJson {
		log.SetFormatter(&logrus.JSONFormatter{})
	}

	//set log level according to configuration
	log.Info("Setting Log Level: ", logLevel)
	level, err := logrus.ParseLevel(logLevel)
	if err != nil {
		log.Error("Invalid Log Level: ", logLevel)
	} else {
		log.SetLevel(level)
	}

	return log
}

func maxDuration(dur time.Duration, durations ...time.Duration) time.Duration {
	ret := dur
	for _, d := range durations {
		if d > ret {
			ret = d
		}
	}
	return ret
}

func setUpXattrClient(
	log *logrus.Logger,
	rootDir string,
) s3wrapper.XattrClient {
	log.Infof("Options.EnableXattrFallback:%t", Options.EnableXattrFallback)
	var xattrClient s3wrapper.XattrClient
	var err error
	xattrClient = s3wrapper.NewOSxAttrClient(log, rootDir)
	if Options.Storage != storage_filesystem {
		return xattrClient
	}
	if Options.EnableXattrFallback {
		xattrClient, err = s3wrapper.NewCompositeXattrClient(
			log,
			s3wrapper.NewOSxAttrClient(log, rootDir),
			s3wrapper.NewFilesystemBasedXattrClient(log, rootDir),
		)
		if err != nil {
			log.WithError(err).Fatalf("failed to initialize xattr handling")
		}
	}
	xattrClientSupported, err := xattrClient.IsSupported()
	if err != nil {
		log.WithError(err).Fatalf("failed to initialize xattr handling")
	}
	if !xattrClientSupported {
		log.Fatalf("Fallback has been disabled and the file system at '%s' doesn't support extended attributes. This happens when using a RHEL NFS server older than 8.4, a NetApp ONTAP older than 9.12.1, or some other file system that doesn't support extended attributes.", rootDir)
	}
	return xattrClient
}

func getOsImages(log *logrus.Logger) (versions.OSImages, error) {

	var osImagesArray models.OsImages
	if Options.EnableImageService && Options.OsImages == "" {
		return nil, errors.New("OS_IMAGES list is empty")
	}
	if Options.EnableImageService {
		err := json.Unmarshal([]byte(Options.OsImages), &osImagesArray)
		if err != nil {
			return nil, fmt.Errorf("Failed to parse OS_IMAGES json %s: %w", Options.OsImages, err)
		}
	}
	osImages, err := versions.NewOSImages(osImagesArray, Options.EnableImageService)
	return osImages, err
}

// startKubeAPIControllers initializes and starts all controllers for KubeAPI mode
func startKubeAPIControllers(
	ctrlMgr manager.Manager,
	log *logrus.Logger,
	bm bminventory.InstallerInternals,
	crdEventsHandler controllers.CRDEventsHandler,
	osImages versions.OSImages,
	versionHandler versions.Handler,
	releaseHandler oc.Release,
	clusterApi cluster.API,
	hostApi host.API,
	manifestsApi manifestsapi.ManifestsAPI,
	generateInsecureIPXEURLs bool,
	sys system.SystemInfo,
) {
	if !Options.EnableKubeAPI {
		return
	}

	failOnError := func(err error, msg string, args ...interface{}) {
		if err != nil {
			log.WithError(err).Fatalf(msg, args...)
		}
	}

	bmoUtils, useConvergedFlow := getBMOUtils(ctrlMgr, log)

	c := ctrlMgr.GetClient()
	r := ctrlMgr.GetAPIReader()
	failOnError((&controllers.InfraEnvReconciler{
		Client:              c,
		APIReader:           r,
		Config:              Options.InfraEnvConfig,
		Log:                 log,
		Installer:           bm,
		CRDEventsHandler:    crdEventsHandler,
		ServiceBaseURL:      Options.BMConfig.ServiceBaseURL,
		ImageServiceBaseURL: Options.BMConfig.ImageServiceBaseURL,
		AuthType:            Options.Auth.AuthType,
		OsImages:            osImages,
		PullSecretHandler:   controllers.NewPullSecretHandler(c, r, bm),
		InsecureIPXEURLs:    generateInsecureIPXEURLs,
		ImageServiceEnabled: Options.EnableImageService,
	}).SetupWithManager(ctrlMgr), "unable to create controller InfraEnv")

	spokeClientFactory, err := spoke_k8s_client.NewFactory(log, nil, sys)
	failOnError(err, "unable to create spoke client factory")

	cluster_client := ctrlMgr.GetClient()
	cluster_reader := ctrlMgr.GetAPIReader()
	failOnError((&controllers.ClusterDeploymentsReconciler{
		Client:                        cluster_client,
		APIReader:                     cluster_reader,
		Log:                           log,
		Scheme:                        ctrlMgr.GetScheme(),
		Installer:                     bm,
		ClusterApi:                    clusterApi,
		HostApi:                       hostApi,
		CRDEventsHandler:              crdEventsHandler,
		Manifests:                     manifestsApi,
		ServiceBaseURL:                Options.BMConfig.ServiceBaseURL,
		PullSecretHandler:             controllers.NewPullSecretHandler(cluster_client, cluster_reader, bm),
		AuthType:                      Options.Auth.AuthType,
		VersionsHandler:               versionHandler,
		SpokeK8sClientFactory:         spokeClientFactory,
		MirrorRegistriesConfigBuilder: mirrorregistries.New(Options.ForceInsecurePolicyJson),
	}).SetupWithManager(ctrlMgr), "unable to create controller ClusterDeployment")

	failOnError((&controllers.AgentReconciler{
		Client:                     ctrlMgr.GetClient(),
		APIReader:                  ctrlMgr.GetAPIReader(),
		Log:                        log,
		Scheme:                     ctrlMgr.GetScheme(),
		Installer:                  bm,
		CRDEventsHandler:           crdEventsHandler,
		ServiceBaseURL:             Options.BMConfig.ServiceBaseURL,
		AuthType:                   Options.Auth.AuthType,
		SpokeK8sClientFactory:      spokeClientFactory,
		ApproveCsrsRequeueDuration: Options.ApproveCsrsRequeueDuration,
		AgentContainerImage:        Options.BMConfig.AgentDockerImg,
		HostFSMountDir:             hostFSMountDir,
		ImageServiceEnabled:        Options.EnableImageService,
		EnableMetal3:               Options.EnableMetal3,
	}).SetupWithManager(ctrlMgr), "unable to create controller Agent")

	if Options.EnableMetal3 && Options.EnableImageService {
		failOnError((&controllers.BMACReconciler{
			Client:                              ctrlMgr.GetClient(),
			APIReader:                           ctrlMgr.GetAPIReader(),
			Log:                                 log,
			Scheme:                              ctrlMgr.GetScheme(),
			Installer:                           bm,
			SpokeK8sClientFactory:               spokeClientFactory,
			ConvergedFlowEnabled:                useConvergedFlow,
			PauseProvisionedBMHs:                Options.PauseProvisionedBMHs,
			StaleProvisioningRemediationEnabled: Options.StaleProvisioningRemediationEnabled,
			Drainer:                             &controllers.KubectlDrainer{},
			Config:                              &Options.BMACConfig,
		}).SetupWithManager(ctrlMgr), "unable to create controller BMH")
	}
	failOnError((&controllers.AgentClusterInstallReconciler{
		Client:           ctrlMgr.GetClient(),
		Log:              log,
		CRDEventsHandler: crdEventsHandler,
	}).SetupWithManager(ctrlMgr), "unable to create controller AgentClusterInstall")

	failOnError((&controllers.AgentClassificationReconciler{
		Client: ctrlMgr.GetClient(),
		Log:    log,
	}).SetupWithManager(ctrlMgr), "unable to create controller AgentClassification")

	failOnError((&controllers.AgentLabelReconciler{
		Client: ctrlMgr.GetClient(),
		Log:    log,
	}).SetupWithManager(ctrlMgr), "unable to create controller AgentLabel")

	if Options.EnableMetal3 && Options.EnableImageService && useConvergedFlow {
		failOnError((&controllers.PreprovisioningImageReconciler{
			Client:           ctrlMgr.GetClient(),
			APIReader:        ctrlMgr.GetAPIReader(),
			Log:              log,
			Installer:        bm,
			CRDEventsHandler: crdEventsHandler,
			VersionsHandler:  versionHandler,
			OcRelease:        releaseHandler,
			Config:           Options.PreprovisioningImageControllerConfig,
			BMOUtils:         bmoUtils,
		}).SetupWithManager(ctrlMgr), "failed to create PreprovisioningImage ceontroller")
	}
	log.Infof("Starting controllers")
	failOnError(ctrlMgr.Start(ctrl.SetupSignalHandler()), "failed to run manager")
}

func isEphemeralService() bool {
	return strings.HasPrefix(Options.GeneratorConfig.InstallInvoker, "agent-installer")
}

func main() {
	err := envconfig.Process(common.EnvConfigPrefix, &Options)
	if err == nil {
		err = Options.HostConfig.Complete()
	}
	log := InitLogs(Options.LogConfig.LogLevel, Options.LogConfig.LogFormat)
	log.Infof("Starting assisted-service version: %s", versions.GetRevision())

	if err != nil {
		log.Fatal(err.Error())
	}

	failOnError := func(err error, msg string, args ...interface{}) {
		if err != nil {
			log.WithError(err).Fatalf(msg, args...)
		}
	}

	port := flag.String("port", "8090", "define port that the service will listen to")
	flag.Parse()

	log.Println("Starting bm service")

	if Options.EnableImageService && Options.BMConfig.ImageServiceBaseURL == "" {
		log.Fatal("IMAGE_SERVICE_BASE_URL is required")
	}

	osImages, err := getOsImages(log)
	failOnError(err, "Failed to initialize OSImages")

	var releaseImagesArray = models.ReleaseImages{}
	versions.ParseReleaseImages(&releaseImagesArray, Options.ReleaseImages, failOnError)

	var releaseSourcesArray = models.ReleaseSources{}
	if Options.ReleaseSourcesConfig.ReleaseSources != "" {
		failOnError(json.Unmarshal([]byte(Options.ReleaseSourcesConfig.ReleaseSources), &releaseSourcesArray),
			"Failed to parse RELEASE_SOURCES json %s", Options.ReleaseSourcesConfig.ReleaseSources)
	}

	var ignoredOpenshiftVersions = []string{}
	versions.ParseIgnoredOpenshiftVersions(&ignoredOpenshiftVersions, Options.IgnoredOpenshiftVersions, failOnError)

	err = events.InitializeEventLimits(Options.EventRateLimits, log)
	failOnError(err, "Failed to initialize event rate limits")

	log.Println(fmt.Sprintf("Started service with OS Images %v, Release Images %v, Release Sources %v, Ignored OpenShift Versions %v",
		Options.OsImages, Options.ReleaseImages, Options.ReleaseSourcesConfig.ReleaseSources, Options.IgnoredOpenshiftVersions))

	slowQueryConfig := slowquery.NewConfig(
		Options.DBSlowQueryScopes,
		Options.DBLogSlowQueries,
		Options.DBSlowQueryThreshold,
		Options.DBSlowQueryHTTPRoutes,
	)
	if slowQueryConfig.Enabled() {
		log.WithFields(logrus.Fields{
			"scopes":         Options.DBSlowQueryScopes,
			"slow_threshold": Options.DBSlowQueryThreshold,
			"http_routes":    Options.DBSlowQueryHTTPRoutes,
		}).Info("GORM scoped slow query logging enabled")
	}

	// Connect to db
	db := setupDB(log, slowQueryConfig)
	defer common.CloseDB(db)

	ctrlMgr, err := createControllerManager()
	failOnError(err, "failed to create controller manager")

	notificationStream := getNotificationStream(log)
	defer notificationStream.Close()

	usageManager := usage.NewManager(log, notificationStream)
	ocmClient := getOCMClient(log)

	authHandler, err := auth.NewAuthenticator(&Options.Auth, ocmClient, log.WithField("pkg", "auth"), db)
	failOnError(err, "failed to create authenticator")
	authzHandler := auth.NewAuthzHandler(&Options.Auth, ocmClient, log.WithField("pkg", "authz"), db)

	crdEventsHandler := createCRDEventsHandler()
	eventsHandler := createEventsHandler(crdEventsHandler, db, authzHandler, notificationStream, log)

	prometheusRegistry := prometheus.DefaultRegisterer
	metricsManagerConfig := &metrics.MetricsManagerConfig{
		DirectoryUsageMonitorConfig: metrics.DirectoryUsageMonitorConfig{
			Directories: []string{Options.WorkDir},
		},
		ClusterMonitorSlowLogThreshold: Options.SlowClusterMonitorLogThreshold,
		HostMonitorSlowLogThreshold:    Options.SlowHostMonitorLogThreshold,
	}
	diskStatsHelper := metrics.NewOSDiskStatsHelper(log)
	metricsManager := metrics.NewMetricsManager(prometheusRegistry, eventsHandler, diskStatsHelper, metricsManagerConfig, log)
	if ocmClient != nil {
		//inject the metric server to the ocm client for purpose of
		//performance monitoring the calls to ACM. This could not be done
		//in the constructor due to a cyclic dependency with the event handler
		ocmClient.SetMetrics(metricsManager)
	}
	authzHandler.SetMetrics(metricsManager)

	Options.InstructionConfig.ReleaseImageMirror = Options.ReleaseImageMirror
	Options.InstructionConfig.CheckClusterVersion = Options.CheckClusterVersion
	Options.OperatorsConfig.CheckClusterVersion = Options.CheckClusterVersion
	//Initialize Provider API
	providerRegistry := registry.InitProviderRegistry(log.WithField("pkg", "provider"))
	// Make sure that prepare for installation timeout is more than the timeouts of all underlying tools + 2m extra
	Options.ClusterConfig.PrepareConfig.PrepareForInstallationTimeout = maxDuration(Options.ClusterConfig.PrepareConfig.PrepareForInstallationTimeout,
		maxDuration(Options.InstructionConfig.DiskCheckTimeout, Options.InstructionConfig.ImageAvailabilityTimeout)+2*time.Minute)
	Options.HostConfig.PrepareConfig.PrepareForInstallationTimeout = maxDuration(Options.HostConfig.PrepareConfig.PrepareForInstallationTimeout,
		maxDuration(Options.InstructionConfig.DiskCheckTimeout, Options.InstructionConfig.ImageAvailabilityTimeout)+1*time.Minute)
	var lead leader.ElectorInterface
	var k8sClient *kubernetes.Clientset
	var startupLeader leader.ElectorInterface

	mirrorRegistriesBuilder := mirrorregistries.New(Options.ForceInsecurePolicyJson)
	sys := system.NewLocalSystemInfo()
	releaseHandler := oc.NewRelease(
		&executer.CommonExecuter{},
		oc.Config{MaxTries: oc.DefaultTries, RetryDelay: oc.DefaltRetryDelay},
		mirrorRegistriesBuilder,
		sys,
	)

	versionHandler, versionsAPIHandler, err := createVersionHandlers(
		log,
		ctrlMgr,
		releaseHandler,
		osImages,
		releaseImagesArray,
		authzHandler,
		releaseSourcesArray,
		ignoredOpenshiftVersions,
		db,
	)
	failOnError(err, "failed to create Versions handlers")
	domainHandler := domains.NewHandler(Options.BMConfig.BaseDNSDomains)
	staticNetworkConfig := staticnetworkconfig.New(log.WithField("pkg", "static_network_config"), Options.StaticNetworkConfig)
	ignitionBuilder, err := ignition.NewBuilder(log.WithField("pkg", "ignition"), staticNetworkConfig, mirrorRegistriesBuilder, releaseHandler, versionHandler)
	failOnError(err, "failed to create ignition builder")
	installConfigBuilder := installcfg.NewInstallConfigBuilder(log.WithField("pkg", "installcfg"), mirrorRegistriesBuilder, providerRegistry, sys, isEphemeralService())

	var xattrClient s3wrapper.XattrClient = setUpXattrClient(
		log,
		filepath.Join(Options.WorkDir, Options.S3Config.S3Bucket),
	)

	var objectHandler = createStorageClient(Options.DeployTarget, Options.Storage, &Options.S3Config,
		Options.WorkDir, log, metricsManager, Options.FileSystemUsageThreshold, xattrClient)
	createS3Bucket(objectHandler, log)

	manifestsApi := manifests.NewManifestsAPI(db, log.WithField("pkg", "manifests"), objectHandler, usageManager)
	operatorsManager := operators.NewManager(log, manifestsApi, Options.OperatorsConfig, objectHandler)
	hwValidator := hardware.NewValidator(log.WithField("pkg", "validators"), Options.HWValidatorConfig, operatorsManager, providerRegistry)
	connectivityValidator := connectivity.NewValidator(log.WithField("pkg", "validators"))
	Options.InstructionConfig.HostFSMountDir = hostFSMountDir
	instructionApi := hostcommands.NewInstructionManager(log.WithField("pkg", "instructions"), db, hwValidator,
		releaseHandler, Options.InstructionConfig, connectivityValidator, eventsHandler, versionHandler, osImages, Options.EnableKubeAPI)

	publicRegistries := map[string]bool{}
	validations.ParsePublicRegistries(publicRegistries, Options.ValidationsConfig.PublicRegistries)
	if mirrorRegistriesBuilder.IsMirrorRegistriesConfigured() {
		var mirrorRegistries []mirrorregistries.RegistriesConf
		if mirrorRegistries, err = mirrorRegistriesBuilder.ExtractLocationMirrorDataFromRegistries(); err != nil {
			log.WithError(err).Warnf("failed to parse mirror registries provided to assisted-service, check your mirror registry config map")
		} else {
			validations.ParseMirrorRegistries(log, publicRegistries, mirrorRegistries)
		}
	}

	pullSecretValidator, err := validations.NewPullSecretValidator(
		publicRegistries,
		authHandler,
		Options.ReleaseImageMirror,
		Options.BMConfig.AgentDockerImg,
		Options.InstructionConfig.InstallerImage,
		Options.InstructionConfig.ControllerImage,
		Options.InstructionConfig.AgentImage,
	)
	failOnError(err, "failed to create pull secret validator")

	log.Println("DeployTarget: " + Options.DeployTarget)

	var ocpClient k8sclient.K8SClient = nil
	switch Options.DeployTarget {
	case deployment_type_k8s:

		cfg, cerr := clientcmd.BuildConfigFromFlags("", "")
		failOnError(cerr, "Failed to create kubernetes cluster config")
		k8sClient = kubernetes.NewForConfigOrDie(cfg)

		startupLeader = leader.NewElector(k8sClient, leader.Config{LeaseDuration: 5 * time.Second,
			RetryInterval: 2 * time.Second, Namespace: Options.LeaderConfig.Namespace, RenewDeadline: 4 * time.Second},
			"assisted-service-migration-helper",
			log.WithField("pkg", "migrationLeader"))

		lead = leader.NewElector(k8sClient, Options.LeaderConfig, "assisted-service-leader-election-helper",
			log.WithField("pkg", "monitor-runner"))

		failOnError(lead.StartLeaderElection(context.Background()), "Failed to start leader")

		ocpClient, err = k8sclient.NewK8SClient("", log)
		failOnError(err, "Failed to create client for OCP")

	case deployment_type_onprem, deployment_type_ocp:

		lead = &leader.DummyElector{}
		startupLeader = lead

		if Options.DeployTarget == deployment_type_ocp {
			ocpClient, err = k8sclient.NewK8SClient("", log)
			failOnError(err, "Failed to create client for OCP")
		}

	default:
		log.Fatalf("not supported deploy target %s", Options.DeployTarget)
	}

	failOnError(autoMigrationWithLeader(startupLeader, db, log), "Failed auto migration process")

	Options.UploaderConfig.AssistedServiceVersion = versions.GetRevision()
	Options.UploaderConfig.Versions = Options.Versions
	if isEphemeralService() {
		Options.UploaderConfig.DeploymentType = "ABI"
	}
	uploadClient := uploader.NewClient(&Options.UploaderConfig, db, log, ocpClient)

	hostApi := host.NewManager(log.WithField("pkg", "host-state"), db, notificationStream, eventsHandler, hwValidator,
		instructionApi, &Options.HWValidatorConfig, metricsManager, &Options.HostConfig, lead, operatorsManager, providerRegistry, Options.EnableKubeAPI, objectHandler, versionHandler,
		Options.EnableSoftTimeouts)
	dnsApi := dns.NewDNSHandler(Options.BMConfig.BaseDNSDomains, log)
	manifestsGenerator := network.NewManifestsGenerator(manifestsApi, Options.ManifestsGeneratorConfig, db)
	clusterApi := cluster.NewManager(Options.ClusterConfig, log.WithField("pkg", "cluster-state"), db,
		notificationStream, eventsHandler, uploadClient, hostApi, metricsManager, manifestsGenerator, lead, operatorsManager,
		ocmClient, objectHandler, dnsApi, authHandler, manifestsApi, Options.EnableSoftTimeouts, usageManager)
	infraEnvApi := infraenv.NewManager(log.WithField("pkg", "host-state"), db, objectHandler)

	clusterEventsUploader := thread.New(
		log.WithField("pkg", "cluster-events-uploader"), "Cluster Events Uploader", Options.ClusterEventsUploaderInterval, clusterApi.UploadEvents)
	clusterEventsUploader.Start()
	defer clusterEventsUploader.Stop()

	clusterStateMonitor := thread.New(
		log.WithField("pkg", "cluster-monitor"), "Cluster State Monitor", Options.ClusterStateMonitorInterval, clusterApi.ClusterMonitoring)
	clusterStateMonitor.Start()
	defer clusterStateMonitor.Stop()

	hostStateMonitor := thread.New(
		log.WithField("pkg", "host-monitor"), "Host State Monitor", Options.HostStateMonitorInterval, hostApi.HostMonitoring)
	hostStateMonitor.Start()
	defer hostStateMonitor.Stop()

	failOnError(
		versions.AddReleaseImagesToDBIfNeeded(db, releaseImagesArray, startupLeader, log, Options.EnableKubeAPI, Options.ReleaseSourcesConfig.ReleaseSources),
		"error occurred while adding configuration release images to the DB if needed",
	)
	openshiftReleaseSyncer, err := releasesources.RunOpenshiftReleaseSyncerIfNeeded(
		releaseSourcesArray, releaseImagesArray, db, log, releaseHandler, lead, startupLeader, Options.EnableKubeAPI, Options.ReleaseSourcesConfig,
	)

	failOnError(err, "error occurred while running OpenShift Release Syncer if needed")
	defer releasesources.StopOpenshiftReleaseSyncerIfNeeded(openshiftReleaseSyncer)

	newUrl, err := s3wrapper.FixEndpointURL(Options.BMConfig.S3EndpointURL)
	failOnError(err, "failed to create valid bm config S3 endpoint URL from %s", Options.BMConfig.S3EndpointURL)
	Options.BMConfig.S3EndpointURL = newUrl

	Options.InstallerCacheConfig.CacheDir = filepath.Join(Options.GeneratorConfig.GetWorkingDirectory(), "installercache")
	installerCache, err := installercache.New(Options.InstallerCacheConfig, eventsHandler, metricsManager, diskStatsHelper, log)
	failOnError(err, "failed to instantiate installercache")

	generator := generator.New(log, objectHandler, Options.GeneratorConfig, providerRegistry, manifestsApi, eventsHandler, installerCache)
	var crdUtils bminventory.CRDUtils
	if ctrlMgr != nil {
		crdUtils = controllers.NewCRDUtils(ctrlMgr.GetClient(), hostApi)
	} else {
		crdUtils = controllers.NewDummyCRDUtils()
	}

	if Options.EnableDeregisterInactiveGC || Options.EnableDeletedUnregisteredGC {
		gc := garbagecollector.NewGarbageCollectors(Options.GCConfig, db, log.WithField("pkg", "garbage_collector"),
			hostApi, clusterApi, infraEnvApi, objectHandler, lead)

		// In operator-deployment, ClusterDeployment is responsible for managing the lifetime of the cluster resource.
		if !Options.EnableKubeAPI && Options.EnableDeregisterInactiveGC {
			deregisterWorker := thread.New(
				log.WithField("garbagecollector", "Deregister Worker"),
				"Deregister Worker",
				Options.DeregisterWorkerInterval,
				gc.DeregisterInactiveClusters)

			deregisterWorker.Start()
			defer deregisterWorker.Stop()
		}

		if Options.EnableDeletedUnregisteredGC {
			deletionWorker := thread.New(
				log.WithField("garbagecollector", "Deletion Worker"),
				"Deletion Worker",
				Options.DeletionWorkerInterval,
				gc.PermanentlyDeleteUnregisteredClustersAndHosts)

			deletionWorker.Start()
			defer deletionWorker.Stop()
		}

		//In operator-deployment, InfraEnv CR is responsible for managing the lifetime of the InfraEnv resource.
		// same applies for hosts
		if !Options.EnableKubeAPI {
			deletionInfraEnvWorker := thread.New(
				log.WithField("garbagecollector", "Orphan Deletion Worker"),
				"Orphan Deletion Worker",
				Options.InfraEnvDeletionWorkerInterval,
				gc.DeleteOrphans)

			deletionInfraEnvWorker.Start()
			defer deletionInfraEnvWorker.Stop()
		}
	}

	// Determine if IPXE artifact URLs need to be http
	serverInfo := servers.New(Options.HTTPListenPort, swag.StringValue(port), Options.HTTPSKeyFile, Options.HTTPSCertFile)
	applyClusterTLSConfig(log, serverInfo)
	generateInsecureIPXEURLs := serverInfo.HTTP != nil

	disconnectedIgnitionGenerator := ignition.NewDisconnectedIgnitionGenerator(
		&executer.CommonExecuter{},
		mirrorRegistriesBuilder,
		installerCache,
		versionHandler,
		log.WithField("pkg", "DisconnectedIgnition"),
		Options.GeneratorConfig.GetWorkingDirectory(),
	)

	bm := bminventory.NewBareMetalInventory(db, notificationStream, log.WithField("pkg", "Inventory"), hostApi, clusterApi, infraEnvApi, Options.BMConfig,
		generator, eventsHandler, objectHandler, metricsManager, usageManager, operatorsManager, authHandler, authzHandler, ocpClient, ocmClient,
		lead, pullSecretValidator, versionHandler, osImages, crdUtils, ignitionBuilder, hwValidator, dnsApi, installConfigBuilder, staticNetworkConfig,
		Options.GCConfig, providerRegistry, generateInsecureIPXEURLs, isEphemeralService(), disconnectedIgnitionGenerator)
	events := events.NewApi(eventsHandler, logrus.WithField("pkg", "eventsApi"), db, metricsManager)

	//Set inner handler chain. Inner handlers requires access to the Route
	innerHandler := func() func(http.Handler) http.Handler {
		return func(h http.Handler) http.Handler {
			wrapped := metrics.WithMatchedRoute(log.WithField("pkg", "matched-h"), prometheusRegistry)(h)

			wrapped = slowquery.Middleware(slowQueryConfig)(wrapped)
			wrapped = paramctx.ContextHandler()(wrapped)
			return wrapped
		}
	}

	jsonConsumer := runtime.JSONConsumer()
	if Options.EnableRejectUnknownFields {
		jsonConsumer = internaljson.UnknownFieldsRejectingConsumer()
	}

	operatorsHandler := handler.NewHandler(operatorsManager, log.WithField("pkg", "operators"), db, eventsHandler, clusterApi)
	h, api, err := restapi.HandlerAPI(restapi.Config{
		AuthAgentAuth:       authHandler.AuthAgentAuth,
		AuthUserAuth:        authHandler.AuthUserAuth,
		AuthWatcherAuth:     authHandler.AuthWatcherAuth,
		AuthURLAuth:         authHandler.AuthURLAuth,
		AuthImageAuth:       authHandler.AuthImageAuth,
		AuthImageURLAuth:    authHandler.AuthImageAuth,
		APIKeyAuthenticator: authHandler.CreateAuthenticator(),
		Authorizer:          authzHandler.CreateAuthorizer(),
		InstallerAPI:        bm,
		EventsAPI:           events,
		Logger:              log.Printf,
		VersionsAPI:         versionsAPIHandler,
		ManagedDomainsAPI:   domainHandler,
		InnerMiddleware:     innerHandler(),
		ManifestsAPI:        manifestsApi,
		OperatorsAPI:        operatorsHandler,
		JSONConsumer:        jsonConsumer,
	})
	api.ServeError = app.WrapServeError()
	failOnError(err, "Failed to init rest handler")

	if Options.Auth.AllowedDomains != "" {
		allowedDomains := strings.Split(strings.ReplaceAll(Options.Auth.AllowedDomains, " ", ""), ",")
		log.Infof("AllowedDomains were provided, enabling CORS with %s as domain list", allowedDomains)
		// enabling CORS with given domain list
		h = app.SetupCORSMiddleware(h, allowedDomains)
	}

	h = gziphandler.GzipHandler(h)
	h = app.WithMetricsResponderMiddleware(h)
	h = app.WithHealthMiddleware(h, []*thread.Thread{hostStateMonitor, clusterStateMonitor},
		log.WithField("pkg", "healthcheck"), Options.LivenessValidationTimeout)
	h = requestid.Middleware(h)
	h = spec.WithSpecMiddleware(h)
	if !isEphemeralService() {
		go startPPROF(log)
	}

	go startKubeAPIControllers(ctrlMgr, log, bm, crdEventsHandler, osImages, versionHandler, releaseHandler, clusterApi, hostApi, manifestsApi, generateInsecureIPXEURLs, sys)

	// Interrupt servers on SIGINT/SIGTERM
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	setupServerForIPXE(serverInfo, h)
	serverInfo.ListenAndServe()
	<-stop
	serverInfo.Shutdown()
}

// Run listen on http and https ports if iPXE artifacts need to be exposed via HTTP
func setupServerForIPXE(serverInfo *servers.ServerInfo, h http.Handler) {
	if serverInfo.HasBothHandlers {
		h = app.WithIPXEScriptMiddleware(h)
	}
	if serverInfo.HTTP != nil {
		serverInfo.HTTP.Handler = h
	}
	if serverInfo.HTTPS != nil {
		serverInfo.HTTPS.Handler = h
	}
}

func applyClusterTLSConfig(log *logrus.Logger, serverInfo *servers.ServerInfo) {
	if Options.TLSMinVersion == "" || serverInfo.HTTPS == nil {
		return
	}
	tlsCfg, err := tlsconfig.BuildTLSConfigFromCLIArgs(Options.TLSMinVersion, Options.TLSCipherSuites, Options.TLSCurvePreferences)
	if err != nil {
		log.WithError(err).Fatal("unable to build TLS config from environment")
	}
	serverInfo.HTTPS.TLSConfig = tlsCfg
	log.Infof("Applied cluster TLS profile: MinVersion=0x%04x, CipherSuites=%d, CurvePreferences=%d", tlsCfg.MinVersion, len(tlsCfg.CipherSuites), len(tlsCfg.CurvePreferences))
}

func setupDB(log logrus.FieldLogger, slowQueryConfig slowquery.Config) *gorm.DB {
	dbConnectionStr, validationErr := Options.DBConfig.LibpqDSN()
	if validationErr != nil {
		log.WithError(validationErr).Fatal("Invalid DB connection config")
	}
	var db *gorm.DB
	var err error
	// Tries to open a db connection every 2 seconds
	retryInterval := 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log.Info("Connecting to DB")
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		db, err = gorm.Open(postgres.Open(dbConnectionStr), &gorm.Config{
			DisableForeignKeyConstraintWhenMigrating: true,
			Logger:                                   slowquery.NewLogger(slowQueryConfig, os.Stdout),
		})
		if err != nil {
			log.WithError(err).Info("Failed to connect to DB, retrying")
			return
		}
		sqlDB, err := db.DB()
		if err != nil {
			log.WithError(err).Info("Failed to get sqlDB, retrying")
			common.CloseDB(db)
			return
		}
		sqlDB.SetMaxIdleConns(Options.MaxIdleConns)
		sqlDB.SetMaxOpenConns(Options.MaxOpenConns)
		sqlDB.SetConnMaxLifetime(Options.ConnMaxLifetime)
		cancel()
	}, retryInterval)
	if ctx.Err().Error() == context.DeadlineExceeded.Error() {
		log.WithError(ctx.Err()).Fatal("Timed out connecting to DB")
	}
	log.Info("Connected to DB")
	return db
}

func getOCMClient(logger *logrus.Logger) *ocm.Client {
	var ocmClient *ocm.Client
	var err error
	if Options.Auth.AuthType == auth.TypeRHSSO {
		ocmClient, err = ocm.NewClient(Options.OCMConfig, logger.WithField("pkg", "ocm"))
		if err != nil {
			logger.WithError(err).Fatal("Failed to Create OCM Client")
		}
	}
	return ocmClient
}

func createS3Bucket(objectHandler s3wrapper.API, log logrus.FieldLogger) {
	if Options.CreateS3Bucket {
		if err := objectHandler.CreateBucket(); err != nil {
			log.Fatal(err)
		}
	}
}

func createStorageClient(deployTarget string, storage string, s3cfg *s3wrapper.Config, fsWorkDir string,
	log logrus.FieldLogger, metricsAPI metrics.API, fsThreshold int, xattrClient s3wrapper.XattrClient) s3wrapper.API {
	var storageClient s3wrapper.API = nil
	if storage != "" {
		switch storage {
		case storage_s3:
			if storageClient = s3wrapper.NewS3Client(s3cfg, log); storageClient == nil { //nolint:staticcheck
				log.Fatal("failed to create S3 client")
			}
		case storage_filesystem:
			storageClient = s3wrapper.NewFSClient(fsWorkDir, log, metricsAPI, fsThreshold, xattrClient)
		default:
			log.Fatalf("unsupported storage client: %s", storage)
		}
	} else {
		// Retain original logic for backwards capability
		switch deployTarget {
		case deployment_type_k8s:
			if storageClient = s3wrapper.NewS3Client(s3cfg, log); storageClient == nil { //nolint:staticcheck
				log.Fatal("failed to create S3 client")
			}
		case deployment_type_onprem, deployment_type_ocp:
			storageClient = s3wrapper.NewFSClient(fsWorkDir, log, metricsAPI, fsThreshold, xattrClient)
		default:
			log.Fatalf("unsupported deploy target %s", deployTarget)
		}
	}
	return storageClient
}

func autoMigrationWithLeader(migrationLeader leader.ElectorInterface, db *gorm.DB, log logrus.FieldLogger) error {
	return migrationLeader.RunWithLeader(context.Background(), func() error {
		log.Infof("Starting manual pre migrations")
		err := migrations.MigratePre(db)
		if err != nil {
			log.WithError(err).Fatal("Manual pre migration process failed")
			return err
		}
		log.Info("Finished manual pre migrations")

		log.Infof("Start automigration")
		err = common.AutoMigrate(db)
		if err != nil {
			log.WithError(err).Fatal("Failed auto migration process")
			return err
		}
		log.Info("Finished automigration")

		log.Infof("Starting manual post migrations")
		err = migrations.MigratePost(db)
		if err != nil {
			log.WithError(err).Fatal("Manual post migration process failed")
			return err
		}
		log.Info("Finished manual post migrations")

		return nil
	})
}

func createEventsHandler(crdEventsHandler controllers.CRDEventsHandler, db *gorm.DB, authzHandler auth.Authorizer, notificationStream stream.Notifier, log logrus.FieldLogger) eventsapi.Handler {
	eventsHandler := events.New(db, authzHandler, notificationStream, log.WithField("pkg", "events"))

	if crdEventsHandler != nil {
		return controllers.NewControllerEventsWrapper(crdEventsHandler, eventsHandler, db, log)
	}
	return eventsHandler
}

func createCRDEventsHandler() controllers.CRDEventsHandler {
	if Options.EnableKubeAPI {
		return controllers.NewCRDEventsHandler()
	}
	return nil
}

func createControllerManager() (manager.Manager, error) {
	if Options.EnableKubeAPI {
		schemes := controllers.GetKubeClientSchemes()
		infraenvLabel, err := labels.NewRequirement(controllers.InfraEnvLabel, selection.Exists, nil)
		if err != nil {
			return nil, err

		}
		cacheByObject := map[client.Object]cache.ByObject{
			&corev1.Secret{}: {
				Label: labels.SelectorFromSet(
					labels.Set{
						controllers.WatchResourceLabel: controllers.WatchResourceValue,
					},
				),
			},
		}
		if Options.EnableMetal3 {
			cacheByObject[&metal3_v1alpha1.PreprovisioningImage{}] = cache.ByObject{
				Label: labels.NewSelector().Add(*infraenvLabel),
			}
		}
		var webhookTLSOpts []func(*tls.Config)
		restCfg := ctrl.GetConfigOrDie()
		if Options.TLSMinVersion != "" {
			tlsCfg, tlsErr := tlsconfig.BuildTLSConfigFromCLIArgs(Options.TLSMinVersion, Options.TLSCipherSuites, Options.TLSCurvePreferences)
			if tlsErr != nil {
				return nil, tlsErr
			}
			webhookTLSOpts = append(webhookTLSOpts, func(cfg *tls.Config) {
				cfg.MinVersion = tlsCfg.MinVersion
				cfg.CipherSuites = tlsCfg.CipherSuites
				cfg.CurvePreferences = tlsCfg.CurvePreferences
			})
		}

		return ctrl.NewManager(restCfg, ctrl.Options{
			Scheme:           schemes,
			WebhookServer:    webhook.NewServer(webhook.Options{Port: 9443, TLSOpts: webhookTLSOpts}),
			LeaderElection:   true,
			LeaderElectionID: "77190dcb.agent-install.openshift.io",
			Cache: cache.Options{
				ByObject: cacheByObject,
			},
		})
	}
	return nil, nil
}

func createVersionHandlers(
	log logrus.FieldLogger,
	ctrlMgr manager.Manager,
	releaseHandler oc.Release,
	osImages versions.OSImages,
	releaseImagesArray models.ReleaseImages,
	authzHandler auth.Authorizer,
	releaseSources models.ReleaseSources,
	ignoredOpenshiftVersions []string,
	db *gorm.DB,
) (versions.Handler, restapi.VersionsAPI, error) {
	var versionsClient client.Client
	if ctrlMgr != nil {
		versionsClient = ctrlMgr.GetClient()
	}

	mustGatherVersionCache := versions.NewMustGatherVersionCache()
	if Options.MustGatherImages != "" {
		var err error

		mustGatherVersionCache, err = versions.NewMustGatherVersionCacheFromJSON(Options.MustGatherImages)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "Failed to parse feature must-gather images JSON %s", Options.MustGatherImages)
		}
	}

	versionsHandler, err := versions.NewHandler(
		log.WithField("pkg", "versions"),
		releaseHandler,
		releaseImagesArray,
		mustGatherVersionCache,
		Options.ReleaseImageMirror,
		versionsClient,
		ignoredOpenshiftVersions,
		db,
		Options.EnableKubeAPI,
		releaseSources,
	)
	if err != nil {
		return nil, nil, err
	}

	versionsAPIHandler := versions.NewAPIHandler(
		log,
		Options.Versions,
		authzHandler,
		versionsHandler,
		osImages,
		releaseSources,
	)

	return versionsHandler, versionsAPIHandler, nil
}

func getNotificationStream(log *logrus.Logger) *stream.NotificationStream {
	metadata := map[string]interface{}{
		"versions": versions.GetListVersionsFromVersions(Options.Versions),
	}
	writer, err := stream.NewWriter(log, Options.EnableNotificationStreaming)
	if err != nil {
		log.WithError(err).Fatal("kafka writer failed to initialize")
	}
	return stream.NewNotificationStream(writer, log, metadata)
}

func getBMOUtils(ctrlMgr manager.Manager, log *logrus.Logger) (controllers.BMOUtils, bool) {
	if !Options.EnableMetal3 {
		log.Info("Metal3 integration is disabled (ENABLE_METAL3=false)")
		return nil, false
	}

	gvk, err := apiutil.GVKForObject(&metal3_v1alpha1.BareMetalHost{}, ctrlMgr.GetScheme())
	if err != nil {
		log.WithError(err).Fatal("BareMetalHost CRD does not exist in cluster")
	}
	if _, err = ctrlMgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		log.WithError(err).Fatal("BareMetalHost CRD does not exist in cluster")
	}

	clientConfig := ctrl.GetConfigOrDie()
	osClient := osclientset.NewForConfigOrDie(clientConfig)
	kubeClient := kubernetes.NewForConfigOrDie(clientConfig)
	bmoUtils := controllers.NewBMOUtils(ctrlMgr.GetAPIReader(),
		osClient,
		kubeClient,
		log.WithField("pkg", "baremetal_operator_utils"),
		Options.EnableKubeAPI,
	)
	useConvergedFlow := Options.AllowConvergedFlow && bmoUtils.ConvergedFlowAvailable()
	return bmoUtils, useConvergedFlow
}

func startPPROF(log *logrus.Logger) {
	log.Printf("Starting pprof... log level: %s\n", log.Level)
	if log.Level == logrus.DebugLevel {
		srv := http.Server{
			Addr:         "localhost:6060",
			WriteTimeout: 600 * time.Second,
			ReadTimeout:  5 * time.Second,
		}
		err := srv.ListenAndServe()
		if err != nil {
			log.Errorf("Failed to start pprof: %s", err)
		}
	}
}
