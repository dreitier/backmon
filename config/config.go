package config

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

type Configuration struct {
	global       *GlobalConfiguration
	http         *HttpConfiguration
	downloads    *DownloadsConfiguration
	environments []*EnvironmentConfiguration
}

var (
	// instance is replaced as a whole by Reload, so that readers always see a consistent configuration
	instance atomic.Pointer[Configuration]
	once     sync.Once
	// loadedConfigPath is the configuration file found at startup; Reload reads the same file again
	loadedConfigPath            string
	configSearchDirectories     []string
	hasGlobalDebugEnabled       bool
	isRunningInBackgroundForced bool
)

const (
	CfgFileName = "config.yaml"
	PathLocal   = "."
	PathGlobal  = "/etc/backmon"
)

func init() {
	flag.BoolVar(&hasGlobalDebugEnabled, "debug", false, "Enable debug log; overwrites any configuration file loglevel")
	flag.BoolVar(&isRunningInBackgroundForced, "background", false, "Run in background; no interactive terminal")

	configSearchDirectories = append(configSearchDirectories, PathLocal)

	userHome, err := os.UserHomeDir()

	if err == nil {
		userHome = fmt.Sprintf("%s%c%s", userHome, os.PathSeparator, ".backmon")
		configSearchDirectories = append(configSearchDirectories, userHome)
	}

	configSearchDirectories = append(configSearchDirectories, PathGlobal)
}

func IsRunningInBackgroundForced() bool {
	return isRunningInBackgroundForced
}

func HasGlobalDebugEnabled() bool {
	return hasGlobalDebugEnabled
}

// GetInstance returns the active configuration. It is loaded on first use and replaced by Reload; callers
// must not keep the returned pointer if they want to see reloaded values.
func GetInstance() *Configuration {
	once.Do(func() {
		instance.Store(CreateFromConfigurationFiles())
	})
	return instance.Load()
}

// Reload reads the configuration file found at startup again and activates it. If the file can't be read
// or is invalid, the active configuration stays untouched and an error is returned. Other than at startup,
// a single invalid environment rejects the whole file: silently dropping an environment which has been
// monitored so far would remove its metrics.
func Reload() (previous *Configuration, current *Configuration, err error) {
	previous = GetInstance()

	if loadedConfigPath == "" {
		return previous, previous, errors.New("no configuration file has been loaded which could be reloaded")
	}

	file, err := os.Open(loadedConfigPath)
	if err != nil {
		return previous, previous, fmt.Errorf("failed to open configuration file: %w", err)
	}

	defer func() { _ = file.Close() }()

	raw, err := Parse(file)
	if err != nil {
		return previous, previous, fmt.Errorf("failed to parse configuration file %s: %w", loadedConfigPath, err)
	}

	current, envErrs := newConfigurationInstance(raw)
	if len(envErrs) > 0 {
		return previous, previous, fmt.Errorf("configuration file %s is invalid: %w", loadedConfigPath, errors.Join(envErrs...))
	}

	instance.Store(current)

	return previous, current, nil
}

// RequiresRestart lists the settings which differ between both configurations but are only applied when
// backmon starts: the listener of the webserver is created once.
func RequiresRestart(previous *Configuration, current *Configuration) []string {
	var changed []string

	if previous.Global().HttpPort() != current.Global().HttpPort() {
		changed = append(changed, "port")
	}

	if !reflect.DeepEqual(previous.Http().Tls, current.Http().Tls) {
		changed = append(changed, "http.tls")
	}

	return changed
}

func (c *Configuration) Global() *GlobalConfiguration {
	return c.global
}

func (c *Configuration) Environments() []*EnvironmentConfiguration {
	return c.environments
}

func (c *Configuration) TotalEnvironments() float64 {
	if nil == c.Environments() {
		return float64(0)
	}

	return float64(len(c.Environments()))
}

func (c *Configuration) Downloads() *DownloadsConfiguration {
	return c.downloads
}

func (c *Configuration) Http() *HttpConfiguration {
	return c.http
}

// CreateFromConfigurationFiles Create a new configuration from default configuration files
func CreateFromConfigurationFiles() *Configuration {
	var file *os.File
	var err error

	if hasGlobalDebugEnabled {
		log.SetLevel(log.DebugLevel)
		log.Debug("Debug log level enabled")
	}

	for _, directory := range configSearchDirectories {
		var possibleConfigPath = filepath.Join(directory, CfgFileName)
		log.Debugf("Checking for configuration file at %s", possibleConfigPath)

		file, err = os.Open(possibleConfigPath)

		if err == nil {
			log.Infof("Found configuration file at location %s", possibleConfigPath)
			loadedConfigPath = possibleConfigPath
			break
		}
	}

	if file == nil {
		log.Fatal("Could not find any configuration file")
	}

	defer func(file *os.File) {
		_ = file.Close()
	}(file)

	cfg, err := Parse(file)
	if err != nil {
		log.Fatalf("Failed to parse configuration file: %s", err)
	}

	return NewConfigurationInstance(cfg)
}

// NewConfigurationInstance Parse all section. Invalid environments are logged and skipped; the process
// exits if no valid environment is left.
func NewConfigurationInstance(cfg Raw) *Configuration {
	r, envErrs := newConfigurationInstance(cfg)

	for _, err := range envErrs {
		log.Error(err)
	}

	if len(r.environments) == 0 {
		log.Fatalf("No valid environments defined in configuration file. Did you miss the `environments` section?")
	}

	return r
}

// newConfigurationInstance parses all sections and returns one error for each invalid environment, or a
// single error if there is no valid environment at all. It never exits the process.
func newConfigurationInstance(cfg Raw) (*Configuration, []error) {
	var globalConfiguration = parseGlobalSection(cfg)
	var httpConfiguration = parseHttpSection(cfg.Sub("http"))
	var downloadsConfiguration = parseDownloadsSection(cfg.Sub("downloads"))
	environmentsConfiguration, envErrs := parseEnvironmentsSection(cfg.Sub("environments"))

	return &Configuration{
		global:       globalConfiguration,
		http:         httpConfiguration,
		downloads:    downloadsConfiguration,
		environments: environmentsConfiguration,
	}, envErrs
}

// ParseDisksSection Parses `disks:` section
func ParseDisksSection(cfg Raw) *DisksConfiguration {
	var r *DisksConfiguration

	const paramInclude = "include"
	const paramExclude = "exclude"
	const paramAllOthers = "all_others"
	// possible values for `all_others`
	const paramAllOthersValueInclude = paramInclude
	const paramAllOthersValueExclude = paramExclude

	// #5:UC2: include is the default behavior
	allOthers := DisksBehaviourInclude

	if cfg.Has(paramAllOthers) {
		rawAllOthers := cfg.String(paramAllOthers)

		switch rawAllOthers {
		case paramAllOthersValueInclude:
			allOthers = DisksBehaviourInclude
		case paramAllOthersValueExclude:
			allOthers = DisksBehaviourExclude
		default:
			log.Warnf("Unknown value for %s. Using 'include' as default value", paramAllOthers)
		}
	}

	includeDisks, includeRegExps := parseIncludeExcludeSection(cfg.StringSlice(paramInclude))
	excludeDisks, excludeRegExps := parseIncludeExcludeSection(cfg.StringSlice(paramExclude))

	r = &DisksConfiguration{
		behaviourForAllOthers: allOthers,
		include:               includeDisks,
		includeRegExps:        includeRegExps,
		exclude:               excludeDisks,
		excludeRegExps:        excludeRegExps,
	}

	return r
}

// Parses `disks.include` and `disks.exclude`
func parseIncludeExcludeSection(rawDiskNames []string) ( /*diskNames */ map[string]SingleDiskConfiguration /* diskRegExps */, []SingleDiskConfiguration) {
	var diskNames = make(map[string]SingleDiskConfiguration)
	var diskRegExps []SingleDiskConfiguration

	for _, diskName := range rawDiskNames {
		singleDiskConfiguration, err := NewSingleDiskConfiguration(diskName)

		if err != nil {
			log.Warnf("Ignoring disk '%s': %s", diskName, err)
			continue
		}

		// put it in the correct bucket
		if singleDiskConfiguration.IsRegularExpression {
			diskRegExps = append(diskRegExps, *singleDiskConfiguration)
		} else {
			diskNames[singleDiskConfiguration.Name] = *singleDiskConfiguration
		}
	}

	return diskNames, diskRegExps
}

func parseHttpSection(cfg Raw) *HttpConfiguration {
	var r *HttpConfiguration

	const paramBasicAuth = "basic_auth"
	const paramTls = "tls"

	var basicAuthConfiguration *BasicAuthConfiguration
	var tlsConfiguration *TlsConfiguration

	if cfg.Has(paramBasicAuth) {
		basicAuthConfiguration = parseBasicAuthConfiguration(cfg.Sub(paramBasicAuth))
	}

	log.Infof("Using HTTP Basic auth: %t", basicAuthConfiguration != nil)

	if cfg.Has(paramTls) {
		tlsConfiguration = parseTlsConfiguration(cfg.Sub(paramTls))
	}

	log.Infof("Using TLS: %t", tlsConfiguration != nil)

	r = &HttpConfiguration{
		BasicAuth: basicAuthConfiguration,
		Tls:       tlsConfiguration,
	}

	return r
}

func parseBasicAuthConfiguration(cfg Raw) *BasicAuthConfiguration {
	var r *BasicAuthConfiguration

	const paramUsername = "username"
	const paramPassword = "password"

	if cfg.Has(paramUsername) && cfg.Has(paramPassword) {
		username := cfg.String(paramUsername)
		password := cfg.String(paramPassword)

		if username != "" && password != "" {
			r = &BasicAuthConfiguration{
				Username: cfg.String(paramUsername),
				Password: cfg.String(paramPassword),
			}
		}
	}

	return r
}

func parseTlsConfiguration(cfg Raw) *TlsConfiguration {
	var r *TlsConfiguration

	const paramKey = "key"
	const paramCertificate = "certificate"
	const paramIsStrict = "strict"

	if cfg.Has(paramKey) && cfg.Has(paramCertificate) {
		key := cfg.String(paramKey)
		certificate := cfg.String(paramCertificate)
		isStrict := false

		if cfg.Has(paramIsStrict) {
			isStrict = cfg.Bool(paramIsStrict)
		}

		if key != "" && certificate != "" {
			r = &TlsConfiguration{
				CertificatePath: cfg.String(paramCertificate),
				PrivateKeyPath:  cfg.String(paramKey),
				IsStrict:        isStrict,
			}
		}
	}

	return r
}

func parseDownloadsSection(cfg Raw) *DownloadsConfiguration {
	var r *DownloadsConfiguration

	const paramEnabled = "enabled"

	enabled := false
	if cfg.Has(paramEnabled) {
		enabled = cfg.Bool(paramEnabled)
	}

	log.Infof("Downloads enabled: %t", enabled)

	r = &DownloadsConfiguration{
		Enabled: enabled,
	}

	return r
}

func parseGlobalSection(cfg Raw) *GlobalConfiguration {
	logLevel := log.InfoLevel

	// if debug log level has not been enabled, set log level to info
	if hasGlobalDebugEnabled {
		logLevel = log.DebugLevel
	}

	if cfg.Has("log_level") {
		parsedLevel, err := log.ParseLevel(cfg.String("log_level"))
		if err == nil {
			logLevel = parsedLevel
		} else {
			log.Warnf("Cannot parse log level, defaulting to 'info': %s", err)
		}
	}

	httpPort := 80
	if cfg.Has("port") {
		httpPort = int(cfg.Int64("port"))
	}

	updateInterval := time.Hour
	if cfg.Has("update_interval") {
		updateInterval = cfg.Duration("update_interval")
	}

	if updateInterval < time.Minute {
		log.Warn("Update interval must not be less than 1 minute, defaulting to 1 hour.")
		updateInterval = time.Hour
	}

	return &GlobalConfiguration{
		logLevel:       logLevel,
		httpPort:       httpPort,
		updateInterval: updateInterval,
	}
}

func parseEnvironmentsSection(cfg Raw) ([]*EnvironmentConfiguration, []error) {
	var envs []*EnvironmentConfiguration
	var errs []error

	for envName := range cfg {
		envCfg := cfg.Sub(envName)

		env, err := parseEnvironmentSection(envCfg, envName)

		if err != nil {
			errs = append(errs, fmt.Errorf("environment '%s' could not be parsed: %w", envName, err))
			continue
		}

		envs = append(envs, env)
	}

	if len(envs) == 0 && len(errs) == 0 {
		errs = append(errs, errors.New("no environments defined, did you miss the `environments` section?"))
	}

	return envs, errs
}

func parseEnvironmentSection(cfg Raw, envName string) (*EnvironmentConfiguration, error) {
	if envName == "" {
		return nil, errors.New("missing environment name")
	}

	if cfg == nil {
		return nil, errors.New("missing environment configuration entries")
	}

	var c *ClientConfiguration
	const paramRegion = "region"
	const paramForcePathStyle = "force_path_style"
	const paramTLSSkipVerify = "tls_skip_verify"
	const paramTLSCAFile = "tls_ca_file"
	const paramProxy = "proxy"
	const paramAccessKeyId = "access_key_id"
	const paramSecretAccessKey = "secret_access_key"
	const assumeRoleArn = "assume_role_arn"
	const paramEndpoint = "endpoint"
	const paramToken = "token"
	const paramAutoDiscoverDisks = "auto_discover_disks"

	// check if local, S3 or Google Cloud Storage environment
	if cfg.Has("path") {
		path := cfg.String("path")
		if path == "" {
			return nil, errors.New("parameter 'path' has been set, but is empty")
		}

		var disks = ParseDisksSection(cfg.Sub("disks"))

		c = &ClientConfiguration{
			Directory: path,
			EnvName:   envName,
			Disks:     disks,
		}
	} else if cfg.Has("s3") {
		s3Cfg := cfg.Sub("s3")
		region := "eu-central-1"
		if s3Cfg.Has(paramRegion) {
			region = s3Cfg.String(paramRegion)
		}

		forcePathStyle := false
		if s3Cfg.Has(paramForcePathStyle) {
			forcePathStyle = s3Cfg.Bool(paramForcePathStyle)
		}

		tlsSkipVerify := false
		if s3Cfg.Has(paramTLSSkipVerify) {
			tlsSkipVerify = s3Cfg.Bool(paramTLSSkipVerify)
		}

		tlsCAFile := s3Cfg.String(paramTLSCAFile)
		if err := validateTLSCAFile(tlsCAFile, tlsSkipVerify, envName); err != nil {
			return nil, err
		}

		proxy := s3Cfg.String(paramProxy)
		if err := validateProxy(proxy, envName); err != nil {
			return nil, err
		}

		autoDiscoverDisks := true
		var disks = ParseDisksSection(cfg.Sub("disks"))

		if s3Cfg.Has(paramAutoDiscoverDisks) {
			autoDiscoverDisks = s3Cfg.Bool(paramAutoDiscoverDisks)
		}

		c = &ClientConfiguration{
			EnvName:           envName,
			Region:            region,
			ForcePathStyle:    forcePathStyle,
			TLSSkipVerify:     tlsSkipVerify,
			TLSCAFile:         tlsCAFile,
			Proxy:             proxy,
			AccessKey:         s3Cfg.String(paramAccessKeyId),
			SecretKey:         s3Cfg.String(paramSecretAccessKey),
			AssumeRoleArn:     s3Cfg.String(assumeRoleArn),
			Endpoint:          s3Cfg.String(paramEndpoint),
			Token:             s3Cfg.String(paramToken),
			AutoDiscoverDisks: autoDiscoverDisks,
			Disks:             disks,
		}
	} else if cfg.Has("gcs") {
		var err error
		c, err = parseGCSSection(cfg.Sub("gcs"), envName)
		if err != nil {
			return nil, err
		}

		c.Disks = ParseDisksSection(cfg.Sub("disks"))
	} else {
		return nil, fmt.Errorf("no supported storage configuration found for environment %s", envName)
	}

	definitions := "backup_definitions.yaml"
	if cfg.Has("definitions") {
		definitions = cfg.String("definitions")
	}

	return &EnvironmentConfiguration{
		Name:        envName,
		Client:      c,
		Definitions: definitions,
	}, nil
}

// validateProxy fails early: a typo in `proxy` would otherwise only show up as failing storage requests
func validateProxy(proxy string, envName string) error {
	if proxy == "" {
		return nil
	}

	proxyURL, err := url.Parse(proxy)
	if err != nil || proxyURL.Scheme == "" || proxyURL.Host == "" {
		return fmt.Errorf("parameter 'proxy' of environment %s is not a valid URL like http://proxy:3128", envName)
	}

	return nil
}

// validateTLSCAFile fails early: an unreadable or empty CA file would otherwise only show up as failing storage requests
func validateTLSCAFile(caFile string, tlsSkipVerify bool, envName string) error {
	if caFile == "" {
		return nil
	}

	if tlsSkipVerify {
		return fmt.Errorf("parameters 'tls_ca_file' and 'tls_skip_verify' of environment %s are mutually exclusive", envName)
	}

	if _, err := LoadCertPool(caFile); err != nil {
		return fmt.Errorf("parameter 'tls_ca_file' of environment %s: %w", envName, err)
	}

	return nil
}

// parseGCSSection parses the `gcs:` section of an environment (Google Cloud Storage)
func parseGCSSection(gcsCfg Raw, envName string) (*ClientConfiguration, error) {
	const paramProjectID = "project_id"
	const paramCredentialsFile = "credentials_file"
	const paramCredentialsJSON = "credentials_json"
	const paramAnonymous = "anonymous"
	const paramEndpoint = "endpoint"
	const paramProxy = "proxy"
	const paramAutoDiscoverDisks = "auto_discover_disks"

	gcs := &GCSConfiguration{
		ProjectID:       gcsCfg.String(paramProjectID),
		CredentialsFile: gcsCfg.String(paramCredentialsFile),
		CredentialsJSON: gcsCfg.String(paramCredentialsJSON),
		Anonymous:       gcsCfg.Bool(paramAnonymous),
	}

	if gcs.CredentialsFile != "" && gcs.CredentialsJSON != "" {
		return nil, fmt.Errorf("parameters 'credentials_file' and 'credentials_json' of environment %s are mutually exclusive", envName)
	}

	if gcs.Anonymous && (gcs.CredentialsFile != "" || gcs.CredentialsJSON != "") {
		return nil, fmt.Errorf("parameter 'anonymous' of environment %s can't be combined with credentials", envName)
	}

	endpoint := gcsCfg.String(paramEndpoint)
	if endpoint != "" {
		endpointURL, err := url.Parse(endpoint)
		if err != nil || (endpointURL.Scheme != "http" && endpointURL.Scheme != "https") || endpointURL.Host == "" {
			return nil, fmt.Errorf("parameter 'endpoint' of environment %s is not a valid URL like https://storage.googleapis.com", envName)
		}
	}

	proxy := gcsCfg.String(paramProxy)
	if err := validateProxy(proxy, envName); err != nil {
		return nil, err
	}

	autoDiscoverDisks := true
	if gcsCfg.Has(paramAutoDiscoverDisks) {
		autoDiscoverDisks = gcsCfg.Bool(paramAutoDiscoverDisks)
	}

	return &ClientConfiguration{
		EnvName:           envName,
		Endpoint:          endpoint,
		Proxy:             proxy,
		AutoDiscoverDisks: autoDiscoverDisks,
		GCS:               gcs,
	}, nil
}
