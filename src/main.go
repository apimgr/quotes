package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/apimgr/quotes/src/blocklists"
	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/geoip"
	"github.com/apimgr/quotes/src/httpclient"
	"github.com/apimgr/quotes/src/logging"
	"github.com/apimgr/quotes/src/mode"
	notifications "github.com/apimgr/quotes/src/notification"
	"github.com/apimgr/quotes/src/overlay"
	owners "github.com/apimgr/quotes/src/owner"
	"github.com/apimgr/quotes/src/paths"
	"github.com/apimgr/quotes/src/scheduler"
	"github.com/apimgr/quotes/src/securitypgp"
	httpapp "github.com/apimgr/quotes/src/server"
	"github.com/apimgr/quotes/src/server/metrics"
	"github.com/apimgr/quotes/src/service"
	sslmanager "github.com/apimgr/quotes/src/ssl"
	"github.com/apimgr/quotes/src/vulndb"
	"gopkg.in/yaml.v3"
)

var serverCLILanguage = "en"

func serverCLIText(key string, values map[string]string) string {
	return i18n.Format(serverCLILanguage, key, values)
}

func serverCLIError(key string, values map[string]string, cause error) error {
	message := serverCLIText("cli.server.errors."+key, values)
	if cause != nil {
		return fmt.Errorf("%s: %w", message, cause)
	}
	return errors.New(message)
}

func blocklistConfigFromServer(source config.BlocklistsConfig) blocklists.Config {
	result := blocklists.Config{Enabled: source.Enabled, AutoUpdate: source.AutoUpdate, ExtraSources: make([]blocklists.Source, 0, len(source.ExtraSources))}
	for _, item := range source.ExtraSources {
		enabled := item.Enabled == nil || *item.Enabled
		result.ExtraSources = append(result.ExtraSources, blocklists.Source{ID: item.ID, Type: blocklists.EntryType(item.Type), URL: item.URL, Enabled: enabled})
	}
	return result
}

func blocklistsNeedInitialUpdate(directory string, cfg blocklists.Config) bool {
	sources := []blocklists.Source{{ID: blocklists.BuiltinID, Enabled: true}}
	sources = append(sources, cfg.ExtraSources...)
	for _, source := range sources {
		if !source.Enabled {
			continue
		}
		for _, filename := range []string{source.ID + ".txt", source.ID + ".last_updated"} {
			if _, err := os.Stat(filepath.Join(directory, filename)); os.IsNotExist(err) {
				return true
			}
		}
	}
	return false
}

func cleanupOldLogArchives(directory string, retentionDays int) error {
	if retentionDays < 1 {
		retentionDays = 7
	}
	entries, err := os.ReadDir(directory)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".gz")
		separator := strings.LastIndex(name, ".")
		if separator < 0 {
			continue
		}
		stamp, err := time.Parse("2006-01-02T150405Z", name[separator+1:])
		if err != nil || !stamp.Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove expired log archive %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func languageFromCLIArgs(args []string) string {
	for index, arg := range args {
		if value, found := strings.CutPrefix(arg, "--lang="); found {
			if language := i18n.Normalize(value); language != "" {
				return language
			}
			return "en"
		}
		if arg == "--lang" && index+1 < len(args) {
			if language := i18n.Normalize(args[index+1]); language != "" {
				return language
			}
			return "en"
		}
	}
	return languageFromEnvironment()
}

func languageFromEnvironment() string {
	value := os.Getenv("LC_ALL")
	if value == "" {
		value = os.Getenv("LANG")
	}
	value = strings.TrimSpace(strings.SplitN(strings.SplitN(value, ".", 2)[0], "@", 2)[0])
	value = strings.ReplaceAll(value, "_", "-")
	if language := i18n.Normalize(value); language != "" {
		return language
	}
	return "en"
}

func flagWasSet(flags *flag.FlagSet, name string) bool {
	set := false
	flags.Visit(func(value *flag.Flag) {
		if value.Name == name {
			set = true
		}
	})
	return set
}

func main() {
	httpclient.InstallServerUserAgent(paths.ProjectName, Version)
	ignoreReloadSignal()
	err := service.RunWindowsService(func(stop <-chan struct{}) error { return runWithStop(os.Args[1:], stop) })
	if err != nil {
		log.Printf("%s: %v", serverCLIText("cli.server.error_prefix", nil), err)
		var exitErr interface{ ExitCode() int }
		if errors.As(err, &exitErr) {
			if exitErr.ExitCode() == 2 {
				log.Print(serverCLIText("cli.server.help_hint", map[string]string{"binary": filepath.Base(os.Args[0])}))
			}
			os.Exit(exitErr.ExitCode())
		}
		os.Exit(1)
	}
}

func closeWithLog(resource string, close func() error) {
	if err := close(); err != nil {
		log.Printf("WARN close %s: %v", resource, err)
	}
}

func isExpectedHTTPServerClose(err error) bool {
	return errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed)
}

func loggingConfig(source config.LoggingConfig, directory, hostname string) logging.Config {
	level := strings.TrimSpace(source.Level)
	if level == "" {
		level = "debug"
		if mode.IsProduction() {
			level = "info"
		}
	}
	return logging.Config{
		Directory: directory, ProjectName: "quotes", Hostname: hostname, Level: level,
		Defaults: logging.KindConfig{Custom: source.Defaults.Custom, Rotate: source.Defaults.Rotate, Keep: source.Defaults.Keep},
		Logs: map[string]logging.KindConfig{
			logging.KindAccess:   logKindConfig(source.Access),
			logging.KindServer:   logKindConfig(source.Server),
			logging.KindError:    logKindConfig(source.Error),
			logging.KindAudit:    logKindConfig(source.Audit),
			logging.KindSecurity: logKindConfig(source.Security),
			logging.KindDebug:    logKindConfig(source.Debug),
		},
	}
}

func logKindConfig(source config.LogKindConfig) logging.KindConfig {
	enabled := source.Enabled
	return logging.KindConfig{
		Enabled: &enabled, Filename: source.Filename, Format: source.Format, Custom: source.Custom,
		Rotate: source.Rotate, Keep: source.Keep, Compress: source.Compress,
	}
}

func run(args []string) error {
	return runWithStop(args, nil)
}

func runWithStop(args []string, serviceStop <-chan struct{}) error {
	serverCLILanguage = languageFromCLIArgs(args)
	flags := flag.NewFlagSet(filepath.Base(os.Args[0]), flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() { printServerHelp(filepath.Base(os.Args[0])) }
	port := flags.String("port", "", serverCLIText("cli.server.flag.port", nil))
	address := flags.String("address", "", serverCLIText("cli.server.flag.address", nil))
	configDir := flags.String("config", "", serverCLIText("cli.server.flag.config", nil))
	dataDir := flags.String("data", "", serverCLIText("cli.server.flag.data", nil))
	cacheDir := flags.String("cache", "", serverCLIText("cli.server.flag.cache", nil))
	logDir := flags.String("log", "", serverCLIText("cli.server.flag.log", nil))
	backupDir := flags.String("backup", "", serverCLIText("cli.server.flag.backup", nil))
	pidFile := flags.String("pid", "", serverCLIText("cli.server.flag.pid", nil))
	baseURL := flags.String("baseurl", "", serverCLIText("cli.server.flag.baseurl", nil))
	daemonize := flags.Bool("daemon", false, serverCLIText("cli.server.flag.daemon", nil))
	modeName := flags.String("mode", "", serverCLIText("cli.server.flag.mode", nil))
	showVersion := flags.Bool("version", false, serverCLIText("cli.server.flag.version", nil))
	flags.BoolVar(showVersion, "v", false, serverCLIText("cli.server.flag.version", nil))
	debug := flags.Bool("debug", false, serverCLIText("cli.server.flag.debug", nil))
	color := flags.String("color", "auto", serverCLIText("cli.server.flag.color", nil))
	lang := flags.String("lang", serverCLILanguage, serverCLIText("cli.server.flag.language", nil))
	showStatus := flags.Bool("status", false, serverCLIText("cli.server.flag.status", nil))
	shellCommand := flags.String("shell", "", serverCLIText("cli.server.flag.shell", nil))
	serviceCommand := flags.Bool("service", false, serverCLIText("cli.server.flag.service", nil))
	serviceInstall := flags.Bool("install", false, serverCLIText("cli.server.flag.install", nil))
	serviceUninstall := flags.Bool("uninstall", false, serverCLIText("cli.server.flag.uninstall", nil))
	serviceDisable := flags.Bool("disable", false, serverCLIText("cli.server.flag.disable", nil))
	maintenanceCommand := flags.Bool("maintenance", false, serverCLIText("cli.server.flag.maintenance", nil))
	assumeYes := flags.Bool("yes", false, serverCLIText("cli.server.flag.yes", nil))
	updateCommand := flags.Bool("update", false, serverCLIText("cli.server.flag.update", nil))
	i2pEnabled := flags.Bool("i2p", false, serverCLIText("cli.server.flag.i2p", nil))
	if command, ok := commandHelp(args, "service", "maintenance", "shell", "update"); ok {
		printCommandHelp(command)
		return nil
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printServerHelp(filepath.Base(os.Args[0]))
			return nil
		}
		return shellCommandError{message: serverCLIText("cli.server.errors.flag_parse", map[string]string{"detail": err.Error()}), code: 2}
	}
	if flagWasSet(flags, "lang") {
		if normalized := i18n.Normalize(*lang); normalized != "" {
			serverCLILanguage = normalized
		} else {
			serverCLILanguage = "en"
		}
	}
	if *shellCommand != "" {
		var shellFlags []string
		flags.VisitAll(func(value *flag.Flag) {
			if len(value.Name) > 1 {
				shellFlags = append(shellFlags, value.Name)
			}
		})
		if err := serverShellOutput(*shellCommand, flags.Args(), filepath.Base(os.Args[0]), shellFlags, os.Stdout); err != nil {
			return serverCLIError("shell_command_failed", nil, err)
		}
		return nil
	}
	dirs, err := paths.Configure(paths.Overrides{Config: *configDir, Data: *dataDir, Cache: *cacheDir, Logs: *logDir, Backup: *backupDir, PID: *pidFile})
	if err != nil {
		return serverCLIError("configure_directories", nil, err)
	}
	configFile := filepath.Join(dirs.Config, "server.yml")
	if flags.NArg() != 0 {
		if *serviceCommand && flags.NArg() == 1 {
			if err := runServiceCommand(flags.Arg(0)); err != nil {
				return serverCLIError("service_action_failed", map[string]string{"action": flags.Arg(0)}, err)
			}
			return nil
		}
		if *maintenanceCommand {
			return maintenanceFailure(runMaintenance(flags.Args(), configFile, *assumeYes))
		}
		if *updateCommand {
			return maintenanceFailure(runUpdateMaintenance(flags.Args(), configFile))
		}
		return serverCLIError("unexpected_arguments", map[string]string{"arguments": strings.Join(flags.Args(), " ")}, nil)
	}
	if *serviceCommand || *serviceInstall || *serviceUninstall || *serviceDisable {
		selected := 0
		for _, value := range []*bool{serviceInstall, serviceUninstall, serviceDisable} {
			if *value {
				selected++
			}
		}
		if selected == 0 && *serviceCommand {
			printCommandHelp("service")
			return nil
		}
		if selected != 1 || !*serviceCommand {
			return serverCLIError("choose_service_action", nil, nil)
		}
		action := "install"
		if *serviceUninstall {
			action = "uninstall"
		}
		if *serviceDisable {
			action = "disable"
		}
		if err := runServiceCommand(action); err != nil {
			return serverCLIError("service_action_failed", map[string]string{"action": action}, err)
		}
		return nil
	}
	if *maintenanceCommand {
		return serverCLIError("maintenance_command_required", map[string]string{"binary": filepath.Base(os.Args[0])}, nil)
	}
	if *updateCommand {
		return maintenanceFailure(runUpdateMaintenance(nil, configFile))
	}
	if i18n.Normalize(*lang) == "" {
		*lang = "en"
	}
	switch strings.ToLower(*color) {
	case "auto":
	case "yes":
		if err := os.Unsetenv("NO_COLOR"); err != nil {
			return serverCLIError("clear_no_color", nil, err)
		}
	case "no":
		if err := os.Setenv("NO_COLOR", "1"); err != nil {
			return serverCLIError("set_no_color", nil, err)
		}
	default:
		return serverCLIError("invalid_color", map[string]string{"value": *color}, nil)
	}
	modeSet, debugSet := false, false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "mode" {
			modeSet = true
		}
		if f.Name == "debug" {
			debugSet = true
		}
	})
	if *showVersion {
		fmt.Println(serverCLIText("cli.server.version", map[string]string{
			"binary": filepath.Base(os.Args[0]), "version": Version, "commit": CommitID,
			"build_date": BuildDate, "go_version": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		}))
		return nil
	}
	if *showStatus {
		statusConfig := configFile
		if !flagWasSet(flags, "lang") {
			serverCLILanguage = configuredServerLanguage(statusConfig, serverCLILanguage)
		}
		statusAddress, statusPort, err := configuredListenAddress(statusConfig)
		if err != nil {
			return serverCLIError("read_status_config", nil, err)
		}
		if *address != "" {
			statusAddress = *address
		}
		if *port != "" {
			statusPort = *port
		}
		body, err := checkServerStatus(statusAddress, statusPort, serverCLILanguage)
		if err != nil {
			return serverCLIError("check_server_status", nil, err)
		}
		fmt.Println(body)
		return nil
	}

	if err := paths.EnsureDirectories(dirs); err != nil {
		return serverCLIError("create_application_directories", nil, err)
	}
	cfgPath := configFile
	_, statErr := os.Stat(cfgPath)
	firstRun := os.IsNotExist(statErr)
	if statErr != nil && !firstRun {
		return serverCLIError("inspect_configuration_file", nil, statErr)
	}
	if firstRun {
		if err := config.SeedFirstRun(cfgPath); err != nil {
			return serverCLIError("initialize_configuration", nil, err)
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return serverCLIError("load_configuration", nil, err)
	}
	if !flagWasSet(flags, "lang") {
		if cfg.Server.I18N.DefaultLanguageConfigured {
			serverCLILanguage = cfg.Server.I18N.DefaultLanguage
		} else {
			serverCLILanguage = languageFromEnvironment()
		}
	}
	i2pFlagSet := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "i2p" {
			i2pFlagSet = true
		}
	})
	if value, set := os.LookupEnv("I2P_ENABLED"); set {
		cfg.Server.I2P.Enabled, err = resolveI2PEnabled(cfg.Server.I2P.Enabled, i2pFlagSet, *i2pEnabled, value, true)
	} else {
		cfg.Server.I2P.Enabled, err = resolveI2PEnabled(cfg.Server.I2P.Enabled, i2pFlagSet, *i2pEnabled, "", false)
	}
	if err != nil {
		return serverCLIError("resolve_i2p_enabled", nil, err)
	}
	if err := mode.Configure(*modeName, modeSet, cfg.Server.Mode, *debug, debugSet); err != nil {
		return serverCLIError("configure_mode", nil, err)
	}
	logging.BufferAuditUntilMirror()
	logger, err := logging.Open(loggingConfig(cfg.Server.Logging, dirs.Logs, cfg.Server.FQDN))
	if err != nil {
		return serverCLIError("open_logs", nil, err)
	}
	defer closeWithLog("application logs", logger.Close)
	log.SetOutput(io.MultiWriter(os.Stderr, logger.Writer()))
	log.SetFlags(0)
	publicIPContext, publicIPCancel := context.WithTimeout(context.Background(), 20*time.Second)
	if err := httpapp.RefreshPublicIPs(publicIPContext); err != nil {
		log.Printf("WARN public IP detection incomplete")
	}
	publicIPCancel()
	for _, key := range config.GeneratedSecretKeys() {
		if err := logger.Audit(logging.AuditRecord{
			Event: "config.secret_generated", Category: "configuration", Severity: "info",
			Actor: logging.Actor{Type: "system"}, Details: map[string]any{"key": key}, Result: "success",
		}); err != nil {
			log.Printf("ERROR audit generated secret: %v", err)
		}
	}
	if mode.IsDebugEnabled() {
		log.SetFlags(log.LstdFlags | log.Lshortfile)
	}
	listenAddress, listenPort, generatedPort := resolveListenSettings(
		cfg.Server.Address,
		cfg.Server.Port,
		*address,
		*port,
		os.Getenv("LISTEN"),
		os.Getenv("PORT"),
	)
	if listenPort == "" {
		listenPort = paths.DefaultPort()
	}
	httpPort, httpsPort, err := parseServerPorts(listenPort, cfg.Server.SSL.Enabled)
	if err != nil {
		return serverCLIError("invalid_port", nil, err)
	}
	if httpsPort != "" {
		cfg.Server.SSL.Enabled = true
	}
	if httpPort == "" && httpsPort == "443" && cfg.Server.SSL.LetsEncrypt.Enabled {
		cfg.Server.SSL.LetsEncrypt.Challenge = "tls-alpn-01"
	}
	if generatedPort {
		cfg.Server.Port = listenPort
		if err := config.Save(); err != nil {
			return serverCLIError("save_generated_port", nil, err)
		}
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "pid" {
			cfg.Server.PIDFile = true
		}
	})
	if *baseURL != "" {
		cfg.Server.BaseURL = *baseURL
	}
	if (*daemonize || cfg.Server.Daemonize) && runtime.GOOS == "windows" {
		fmt.Fprintln(os.Stderr, serverCLIText("cli.server.daemon_unsupported", nil))
		fmt.Fprintln(os.Stderr, serverCLIText("cli.server.start_foreground", nil))
	} else if (*daemonize || cfg.Server.Daemonize) && serviceStop == nil && !paths.IsRunningInContainer() && os.Getenv("_DAEMON_CHILD") != "1" {
		parent, err := daemonizeProcess(args)
		if err != nil {
			return serverCLIError("daemonize", nil, err)
		}
		if parent {
			return nil
		}
	}
	listenerPort := httpPort
	if listenerPort == "" {
		listenerPort = httpsPort
	}
	ports := []string{listenerPort}
	if httpPort != "" && httpsPort != "" {
		ports = []string{httpPort, httpsPort}
	}
	needsElevation := false
	for _, candidate := range ports {
		if err := validateListenAddress(listenAddress, candidate); err != nil {
			return serverCLIError("invalid_listen_address", nil, err)
		}
		portNumber, _ := strconv.Atoi(candidate)
		needsElevation = needsElevation || portNumber < 1024
	}
	if needsElevation && !service.IsElevated() {
		if !service.CanEscalate() {
			return serverCLIError("privileged_port", map[string]string{"port": strings.Join(ports, ",")}, nil)
		}
		fmt.Fprintln(os.Stderr, serverCLIText("cli.server.elevation_prompt", map[string]string{"port": strings.Join(ports, ",")}))
		if !confirmYes() {
			return serverCLIError("elevation_declined", nil, nil)
		}
		if err := service.ExecElevated(os.Args); err != nil {
			return serverCLIError("elevate_process", nil, err)
		}
		return nil
	}
	store, err := catalog.LoadEmbedded()
	if err != nil {
		return serverCLIError("load_quote_catalog", nil, err)
	}
	var sslConfig config.SSLConfig
	minTLSVersion := uint16(tls.VersionTLS12)
	var sslManager *sslmanager.Manager
	var tlsConfig *tls.Config
	var sslDomains []string

	serverAddress := net.JoinHostPort(listenAddress, listenerPort)
	listener, err := net.Listen("tcp", serverAddress)
	if err != nil {
		return serverCLIError("listen", map[string]string{"address": serverAddress}, err)
	}
	var httpsListener net.Listener
	if httpPort != "" && httpsPort != "" {
		httpsAddress := net.JoinHostPort(listenAddress, httpsPort)
		httpsListener, err = net.Listen("tcp", httpsAddress)
		if err != nil {
			_ = listener.Close()
			return serverCLIError("listen", map[string]string{"address": httpsAddress}, err)
		}
		defer func() { _ = httpsListener.Close() }()
	}
	if err := service.PrepareRuntimeIdentity(dirs.Config, dirs.Data, dirs.Database, dirs.Cache, dirs.Logs, dirs.Backup, filepath.Dir(dirs.PID)); err != nil {
		_ = listener.Close()
		return serverCLIError("prepare_service_identity", nil, err)
	}
	pidPath := ""
	if cfg.Server.PIDFile && !paths.IsRunningInContainer() {
		pidPath = dirs.PID
		if _, _, err := paths.CheckPIDFile(pidPath); err != nil {
			_ = listener.Close()
			return serverCLIError("check_pid_file", nil, err)
		}
		if err := paths.AcquirePIDFile(pidPath); err != nil {
			_ = listener.Close()
			return serverCLIError("acquire_pid_file", nil, err)
		}
		defer func() {
			if err := paths.RemovePIDFile(pidPath); err != nil {
				log.Printf("remove PID file: %v", err)
			}
		}()
	}
	legacySecrets, err := config.LegacyDatabaseSecrets(filepath.Join(dirs.Config, "secrets.yml"))
	if err != nil {
		_ = listener.Close()
		return serverCLIError("read_legacy_database_secrets", nil, err)
	}
	databaseStore, err := database.OpenConfiguredForServer(cfg.Server.Database.Driver, cfg.Server.Database.URL, cfg.Server.Database.Token, database.Pool{}, legacySecrets)
	if err != nil {
		_ = listener.Close()
		return serverCLIError("open_database", nil, err)
	}
	if databaseStore != nil {
		if err := installAuditMirror(databaseStore); err != nil {
			log.Printf("WARN audit mirror initialization failed")
		}
	}
	retryInterval, _ := time.ParseDuration(cfg.Server.Maintenance.SelfHealing.RetryInterval)
	databaseStore.SetSelfHealingPolicy(retryInterval, cfg.Server.Maintenance.SelfHealing.MaxAttempts)
	databaseMaintenance := databaseStore == nil
	if databaseStore != nil {
		_, databaseMaintenance = databaseStore.SchemaMaintenance()
	}
	operatorTokenRegenerated := false
	for _, generatedSecret := range config.GeneratedSecretKeys() {
		operatorTokenRegenerated = operatorTokenRegenerated || generatedSecret == "server.token"
	}
	if !databaseMaintenance {
		if err := RecoverSecretRotations(context.Background(), databaseStore, cfgPath, filepath.Join(dirs.Config, "security")); err != nil {
			_ = databaseStore.Close()
			_ = listener.Close()
			return serverCLIError("recover_secret_rotations", nil, err)
		}
		cfg, err = config.Load(cfgPath)
		if err != nil {
			_ = databaseStore.Close()
			_ = listener.Close()
			return serverCLIError("reload_configuration_after_secret_recovery", nil, err)
		}
		if err := RotateAutomaticSecrets(context.Background(), databaseStore, operatorTokenRegenerated, time.Now().UTC()); err != nil {
			_ = databaseStore.Close()
			_ = listener.Close()
			return serverCLIError("rotate_automatic_secrets", nil, err)
		}
	}
	sslConfig = cfg.Server.SSL
	if strings.EqualFold(strings.TrimSpace(sslConfig.MinVersion), "TLS1.3") {
		minTLSVersion = tls.VersionTLS13
	}
	sslManager = sslmanager.NewManager(sslmanager.Config{
		Enabled: sslConfig.Enabled, CertPath: filepath.Join(dirs.Config, "ssl", "letsencrypt"),
		Cert: sslConfig.Cert, Key: sslConfig.Key, MinVersion: minTLSVersion,
		LetsEncrypt: sslmanager.LetsEncryptConfig{Enabled: sslConfig.LetsEncrypt.Enabled, Email: sslConfig.LetsEncrypt.Email, Challenge: sslConfig.LetsEncrypt.Challenge, Staging: sslConfig.LetsEncrypt.Staging, DNSProviderType: sslConfig.LetsEncrypt.DNSProvider, DNSCredentials: sslConfig.LetsEncrypt.DNSCredentials},
	})
	sslDomains = make([]string, 0, 1)
	if sslConfig.Enabled {
		for _, domain := range strings.Split(os.Getenv("DOMAIN"), ",") {
			if domain = strings.TrimSpace(domain); domain != "" {
				sslDomains = append(sslDomains, domain)
			}
		}
		if len(sslDomains) == 0 && strings.TrimSpace(cfg.Server.FQDN) != "" {
			sslDomains = append(sslDomains, strings.TrimSpace(cfg.Server.FQDN))
		}
		if len(sslDomains) == 0 && (sslConfig.LetsEncrypt.Enabled || sslConfig.Cert == "" || sslConfig.Key == "") {
			_ = databaseStore.Close()
			_ = listener.Close()
			return fmt.Errorf("SSL requires server.fqdn or DOMAIN to be configured")
		}
		if sslConfig.LetsEncrypt.Enabled && strings.EqualFold(strings.TrimSpace(sslConfig.LetsEncrypt.Challenge), "dns-01") {
			if err := sslManager.ValidateDNSProvider(); err != nil {
				log.Printf("ERROR DNS provider validation failed: %v", err)
			}
		}
		tlsConfig, err = sslManager.GetTLSConfig(sslDomains)
		if err != nil {
			_ = databaseStore.Close()
			_ = listener.Close()
			return fmt.Errorf("load SSL certificate: %w", err)
		}
	}
	if strings.EqualFold(strings.TrimSpace(sslConfig.LetsEncrypt.Challenge), "dns-01") {
		if err := syncDNSValidationState(context.Background(), databaseStore, sslConfig.LetsEncrypt.DNSProvider, sslConfig.LetsEncrypt.DNSCredentials); err != nil {
			log.Printf("WARN DNS validation metadata unavailable")
		}
		if sslManager.DNSCertificateIssued() {
			if err := markDNSCredentialValidated(context.Background(), databaseStore); err != nil {
				log.Printf("WARN could not record DNS credential validation")
			}
		}
	}
	for _, key := range databaseStore.GeneratedSecretNames() {
		if err := logger.Audit(logging.AuditRecord{
			Event: "config.secret_generated", Category: "configuration", Severity: "info",
			Actor: logging.Actor{Type: "system"}, Details: map[string]any{"key": key}, Result: "success",
		}); err != nil {
			log.Printf("ERROR audit generated database secret: %v", err)
		}
	}
	if len(legacySecrets) > 0 && !databaseMaintenance {
		if err := config.RemoveLegacyDatabaseSecrets(filepath.Join(dirs.Config, "secrets.yml")); err != nil {
			_ = databaseStore.Close()
			_ = listener.Close()
			return serverCLIError("remove_legacy_database_secrets", nil, err)
		}
	}
	defer func() { closeWithLog("application database", databaseStore.Close) }()
	cacheTimeout, parseErr := time.ParseDuration(cfg.Server.Cache.Timeout)
	if parseErr != nil || cacheTimeout <= 0 {
		cacheTimeout = 5 * time.Second
	}
	cacheTTL, parseErr := time.ParseDuration(cfg.Server.Cache.TTL)
	if parseErr != nil || cacheTTL <= 0 {
		cacheTTL = time.Hour
	}
	cacheCtx, cacheCancel := context.WithTimeout(context.Background(), cacheTimeout)
	cache, cacheErr := database.OpenCache(cacheCtx, database.CacheConfig{
		Type: cfg.Server.Cache.Type, URL: cfg.Server.Cache.URL, Host: cfg.Server.Cache.Host,
		Port: cfg.Server.Cache.Port, Username: cfg.Server.Cache.Username, Password: cfg.Server.Cache.Password,
		DB: cfg.Server.Cache.DB, TLS: cfg.Server.Cache.TLS, TLSSkipVerify: cfg.Server.Cache.TLSSkipVerify,
		TLSCA: cfg.Server.Cache.TLSCA, TLSCert: cfg.Server.Cache.TLSCert, TLSKey: cfg.Server.Cache.TLSKey,
		ConfigDir: dirs.Config, PoolSize: cfg.Server.Cache.PoolSize, MinIdle: cfg.Server.Cache.MinIdle,
		Timeout: cacheTimeout, Prefix: cfg.Server.Cache.Prefix, TTL: cacheTTL,
	})
	cacheCancel()
	if cacheErr != nil {
		log.Printf("WARN configured cache unavailable; using in-process cache: %v", cacheErr)
		cache, cacheErr = database.OpenCache(context.Background(), database.CacheConfig{Type: "memory", Prefix: cfg.Server.Cache.Prefix, TTL: cacheTTL})
		if cacheErr != nil {
			_ = listener.Close()
			return serverCLIError("initialize_fallback_cache", nil, cacheErr)
		}
	}
	if cache != nil {
		defer func() { closeWithLog("application cache", cache.Close) }()
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpapp.FlushHealthStats(ctx, databaseStore); err != nil {
			log.Printf("health stats shutdown flush failed")
		}
	}()
	mailCtx, mailCancel := context.WithTimeout(context.Background(), 90*time.Second)
	notifier, err := notifications.Start(mailCtx, notifications.Config{
		SMTP:     notifications.SMTPConfig{Host: cfg.Server.Notifications.Email.SMTP.Host, Port: cfg.Server.Notifications.Email.SMTP.Port, Username: cfg.Server.Notifications.Email.SMTP.Username, Password: cfg.Server.Notifications.Email.SMTP.Password, TLS: cfg.Server.Notifications.Email.SMTP.TLS},
		FromName: cfg.Server.Notifications.Email.From.Name, FromEmail: cfg.Server.Notifications.Email.From.Email, ReplyTo: cfg.Server.Notifications.Email.ReplyTo,
		AppName: "Quotes", AppURL: cfg.Server.BaseURL, FQDN: cfg.Server.FQDN, ConfigDir: dirs.Config, Language: cfg.Server.I18N.DefaultLanguage,
	}, func(level, event string, fields map[string]string) {
		log.Printf("level=%s event=%s fields=%v", level, event, fields)
	})
	mailCancel()
	if err != nil {
		_ = listener.Close()
		return serverCLIError("initialize_notifications", nil, err)
	}
	defer func() { closeWithLog("notification service", notifier.Close) }()
	maintenanceRecipient := strings.TrimSpace(cfg.Server.Contact.Admin.Email)
	maintenanceNotify := cfg.Server.Maintenance.Notify
	if databaseMaintenance {
		if state, pending := databaseStore.SchemaMaintenance(); pending {
			recordMaintenanceAudit(logger, "server.maintenance_entered", state, 0, "success")
			if maintenanceNotify.OnEnter {
				sendMaintenanceNotice(notifier, maintenanceRecipient, cfg.Server.I18N.DefaultLanguage, state, "email.maintenance_events.entered", 0, "email.maintenance_actions.retrying")
			}
			if state.Exhausted {
				recordMaintenanceExhausted(logger, notifier, maintenanceRecipient, cfg.Server.I18N.DefaultLanguage, state)
			}
		}
	}
	var metricsRegistry *metrics.Registry
	if cfg.Server.Metrics.Enabled {
		tokens := cfg.Server.Metrics.Auth.Tokens
		if tokens == nil {
			tokens = make(map[string]string)
		}
		var generatedMetricTokens []string
		for _, name := range []string{"prometheus", "grafana", "loki"} {
			if strings.TrimSpace(tokens[name]) == "" {
				tokens[name], err = metrics.GenerateToken()
				if err != nil {
					_ = listener.Close()
					return serverCLIError("generate_metrics_token", nil, err)
				}
				generatedMetricTokens = append(generatedMetricTokens, "metrics."+name+".token")
			}
		}
		if err := config.SaveMetricsTokens(filepath.Join(dirs.Config, "secrets.yml"), tokens); err != nil {
			_ = listener.Close()
			return serverCLIError("save_metrics_tokens", nil, err)
		}
		for _, key := range generatedMetricTokens {
			if err := logger.Audit(logging.AuditRecord{
				Event: "config.secret_generated", Category: "configuration", Severity: "info",
				Actor: logging.Actor{Type: "system"}, Details: map[string]any{"key": key}, Result: "success",
			}); err != nil {
				log.Printf("ERROR audit generated metric token: %v", err)
			}
		}
		cfg.Server.Metrics.Auth.Tokens = tokens
		maxAge, parseErr := time.ParseDuration(cfg.Server.Metrics.Loki.MaxAge)
		if parseErr != nil || maxAge <= 0 {
			maxAge = time.Hour
		}
		metricConfig := metrics.Config{ProjectName: "quotes", Version: Version, Commit: CommitID, BuildDate: BuildDate, DataDir: dirs.Data, Tokens: tokens, AllowUnauthenticated: cfg.Server.Metrics.Auth.AllowUnauthenticated, IncludeSystem: cfg.Server.Metrics.IncludeSystem, IncludeRuntime: cfg.Server.Metrics.IncludeRuntime, LokiMaxEntries: cfg.Server.Metrics.Loki.MaxEntries, LokiMaxAge: maxAge}
		metricsRegistry, err = metrics.New(metricConfig)
		if err != nil {
			_ = listener.Close()
			return serverCLIError("initialize_metrics", nil, err)
		}
		defer metricsRegistry.Close()
		var quoteCount int64
		for _, count := range store.Categories() {
			quoteCount += int64(count)
		}
		metricsRegistry.SetBusinessCounts(quoteCount, quoteCount)
	}
	cookieMaxAge, err := tokenCookieDuration(cfg.Server.Tokens.CookieMaxAge)
	if err != nil {
		_ = listener.Close()
		return serverCLIError("invalid_owner_cookie_lifetime", nil, err)
	}
	ownerService, err := owners.NewWithPolicy(databaseStore, cfg.Server.EncryptionKey, owners.Policy{MaxLinked: cfg.Server.Tokens.MaxLinked, CookieMaxAge: cookieMaxAge, IdlePurgeDays: cfg.Server.Tokens.IdlePurgeDays})
	if err != nil {
		_ = listener.Close()
		return serverCLIError("initialize_owner_tokens", nil, err)
	}
	geoManager, geoErr := geoip.Open(filepath.Join(dirs.Security, "geoip"))
	if geoErr != nil {
		log.Printf("GeoIP is unavailable; requests will fail open: %v", geoErr)
		geoManager = nil
	}
	if geoManager != nil {
		defer func() { closeWithLog("GeoIP manager", geoManager.Close) }()
		if !geoManager.Available(geoip.CountryDatabase) {
			log.Printf("GeoIP country database is missing; country filtering is skipped until geoip_update succeeds")
		}
	}
	trustedBlocklistPrefixes := make([]netip.Prefix, 0, len(cfg.Server.TrustedProxies.Additional))
	for _, rawPrefix := range cfg.Server.TrustedProxies.Additional {
		if prefix, parseErr := netip.ParsePrefix(strings.TrimSpace(rawPrefix)); parseErr == nil {
			trustedBlocklistPrefixes = append(trustedBlocklistPrefixes, prefix.Masked())
		}
	}
	blocklistConfig := blocklistConfigFromServer(cfg.Server.Security.Blocklists)
	blocklistManager, blocklistErr := blocklists.Open(filepath.Join(dirs.Security, "blocklists"), trustedBlocklistPrefixes, nil)
	if blocklistErr != nil {
		log.Printf("WARN blocklist manager unavailable: %v", blocklistErr)
		blocklistManager = nil
	} else {
		if err := blocklistManager.Load(blocklistConfig); err != nil {
			log.Printf("WARN existing blocklists could not be loaded: %v", err)
		}
		if blocklistConfig.Enabled && blocklistsNeedInitialUpdate(filepath.Join(dirs.Security, "blocklists"), blocklistConfig) {
			updateCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			results, updateErr := blocklistManager.Update(updateCtx, blocklistConfig)
			cancel()
			for _, result := range results {
				if result.Err != nil {
					log.Printf("WARN blocklist source update failed source=%s", result.ID)
				}
			}
			if updateErr != nil {
				log.Printf("WARN initial blocklist update incomplete")
			}
		}
	}
	vulnerabilityDB, vulnerabilityErr := vulndb.New(vulndb.Config{Directory: dirs.Security, NVDAPIKey: cfg.Data.CVE.APIKey, NVDSource: cfg.Data.CVE.Source, Trivy: vulndb.TrivyConfig{Enabled: cfg.Data.Trivy.Enabled, Source: cfg.Data.Trivy.Source}, OCIPuller: vulndb.HTTPRegistryPuller{}})
	if vulnerabilityErr != nil {
		log.Printf("WARN vulnerability database manager unavailable: %v", vulnerabilityErr)
		vulnerabilityDB = nil
	} else {
		defer func() { closeWithLog("vulnerability database manager", vulnerabilityDB.Close) }()
	}
	var pgpManager *securitypgp.Manager
	if installationSecret, secretErr := databaseStore.Secret(context.Background(), "installation_secret"); secretErr == nil {
		pgpManager, secretErr = securitypgp.New(filepath.Join(dirs.Config, "security"), installationSecret)
		clear(installationSecret)
		if secretErr != nil {
			log.Printf("WARN PGP key manager unavailable: %v", secretErr)
		} else {
			pgpManager.SetSecretProvider(func() ([]byte, error) {
				return databaseStore.Secret(context.Background(), "installation_secret")
			})
			defer pgpManager.Close()
			if recoveryErr := recoverPGPRotation(context.Background(), databaseStore, pgpManager); recoveryErr != nil {
				return serverCLIError("initialize_pgp_rotation_recovery", nil, recoveryErr)
			}
		}
	} else {
		log.Printf("WARN PGP installation secret unavailable")
	}
	timezone := cfg.Server.Scheduler.Timezone
	if timezone == "" {
		timezone = "America/New_York"
	}
	if _, zoneErr := time.LoadLocation(timezone); zoneErr != nil {
		log.Printf("WARN invalid server.scheduler.timezone %q; using America/New_York", timezone)
		timezone = "America/New_York"
		if _, fallbackErr := time.LoadLocation(timezone); fallbackErr != nil {
			log.Printf("WARN scheduler default timezone unavailable; using UTC")
			timezone = "UTC"
		}
	}
	catchUpWindow, err := time.ParseDuration(cfg.Server.Scheduler.CatchUpWindow)
	if err != nil || catchUpWindow < 0 {
		log.Printf("WARN invalid server.scheduler.catch_up_window; using 1h")
		catchUpWindow = time.Hour
	}
	schedulerRunner, err := scheduler.NewWithStore(databaseStore, timezone, catchUpWindow)
	if err != nil {
		_ = listener.Close()
		return serverCLIError("initialize_scheduler", nil, err)
	}
	if metricsRegistry != nil {
		schedulerRunner.SetObserver(func(name, status string, duration time.Duration, running bool, lastRun time.Time) {
			metricsRegistry.RecordScheduler(name, status, duration, running, lastRun)
		})
	}
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()
	var appHandler http.Handler
	i2pManager := overlay.NewI2PManager(appCtx, cfg.Server.I2P, dirs.Config, dirs.Data, dirs.Logs, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if appHandler == nil {
			cookieLanguage := ""
			if cookie, cookieErr := r.Cookie("lang"); cookieErr == nil {
				cookieLanguage = cookie.Value
			}
			language := i18n.ResolveAvailable(r.URL.Query().Get("lang"), cookieLanguage, r.Header.Get("Accept-Language"), cfg.Server.I18N.DefaultLanguage, cfg.Server.I18N.AvailableLanguages)
			http.Error(w, i18n.Translate(language, "errors.api.unavailable"), http.StatusServiceUnavailable)
			return
		}
		appHandler.ServeHTTP(w, r)
	}))
	torManager := overlay.NewTorManager(appCtx, cfg.Server.Tor)
	for name, task := range cfg.Server.Scheduler.Tasks {
		if name == "blocklist_update" && (!blocklistConfig.Enabled || !blocklistConfig.AutoUpdate) {
			continue
		}
		if name == "tor_health" && !overlay.TorInstalled(cfg.Server.Tor.Binary) {
			continue
		}
		if name == "i2p_health" && !cfg.Server.I2P.Enabled {
			continue
		}
		var callback func() error
		switch name {
		case "token_cleanup":
			callback = func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := ownerService.PurgeIdleOwners(ctx); err != nil {
					return serverCLIError("purge_idle_owners", nil, err)
				}
				return databaseStore.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, databaseStore.MapObjectNames(`DELETE FROM captcha_challenges WHERE expires_at <= ?`), time.Now().UTC().Format(time.RFC3339Nano))
					return err
				})
			}
		case "public_ip_refresh":
			callback = func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				return httpapp.RefreshPublicIPs(ctx)
			}
		case "cookie_key_rotation":
			callback = func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				return RotateAutomaticSecrets(ctx, databaseStore, false, time.Now().UTC())
			}
		case "health_probe":
			callback = func() error {
				httpapp.RefreshHealthProbes()
				return nil
			}
		case "database_check":
			callback = func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				db, err := databaseStore.Read(ctx)
				if err != nil {
					return err
				}
				return db.PingContext(ctx)
			}
		case "ssl_renewal":
			if sslConfig.Enabled && sslConfig.LetsEncrypt.Enabled {
				callback = func() error {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
					defer cancel()
					renewed, validUntil, err := sslManager.Renew(ctx, sslDomains)
					if err != nil {
						_ = logger.Audit(logging.AuditRecord{Event: "ssl.renewal_failed", Category: "security", Severity: "error", Actor: logging.Actor{Type: "system"}, Details: map[string]any{"domains": sslDomains, "error": err.Error()}, Result: "failure"})
						if maintenanceRecipient != "" && notifier.Status().Enabled {
							notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 15*time.Second)
							defer notifyCancel()
							expiresIn, expiryDate := "unknown", "unknown"
							if !validUntil.IsZero() {
								expiresIn = time.Until(validUntil).Round(time.Hour).String()
								expiryDate = validUntil.UTC().Format(time.RFC3339)
							}
							_ = notifier.SendTemplate(notifyCtx, "ssl_renewal_failed", maintenanceRecipient, map[string]string{"error": err.Error(), "expires_in": expiresIn, "expiry_date": expiryDate, "next_retry": "1 day"})
						}
						return err
					}
					if renewed {
						if strings.EqualFold(strings.TrimSpace(sslConfig.LetsEncrypt.Challenge), "dns-01") {
							if err := markDNSCredentialValidated(ctx, databaseStore); err != nil {
								return err
							}
						}
						_ = logger.Audit(logging.AuditRecord{Event: "ssl.renewed", Category: "security", Severity: "info", Actor: logging.Actor{Type: "system"}, Details: map[string]any{"domains": sslDomains}, Result: "success"})
						if maintenanceRecipient != "" && notifier.Status().Enabled {
							ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
							defer cancel()
							_ = notifier.SendTemplate(ctx, "ssl_renewed", maintenanceRecipient, map[string]string{"valid_until": validUntil.UTC().Format(time.RFC3339)})
						}
					}
					return nil
				}
			}
		case "disk_check":
			callback = func() error {
				total, available, err := service.DiskSpace(dirs.Data)
				if err != nil {
					return err
				}
				if total <= 0 {
					return nil
				}
				used := int((total - available) * 100 / total)
				threshold := cfg.Server.Notifications.DiskLow.ThresholdPercent
				if threshold < 1 || threshold > 100 {
					threshold = 85
				}
				if used < threshold || maintenanceRecipient == "" || !notifier.Status().Enabled {
					return nil
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				return notifier.SendTemplate(ctx, "disk_low", maintenanceRecipient, map[string]string{"path": dirs.Data, "used_percent": strconv.Itoa(used), "free": strconv.FormatInt(available, 10), "threshold_percent": strconv.Itoa(threshold)})
			}
		case "geoip_update":
			if geoManager != nil {
				callback = func() error {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
					defer cancel()
					return geoManager.Update(ctx)
				}
			}
		case "blocklist_update":
			if blocklistManager != nil {
				callback = func() error {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
					defer cancel()
					results, err := blocklistManager.Update(ctx, blocklistConfig)
					for _, result := range results {
						if result.Err != nil {
							log.Printf("WARN blocklist source update failed source=%s", result.ID)
						}
					}
					return err
				}
			}
		case "cve_update":
			callback = func() error {
				if vulnerabilityDB == nil {
					return errors.New("vulnerability database manager is unavailable")
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
				defer cancel()
				nvdErr := vulnerabilityDB.UpdateNVD(ctx)
				trivyErr := vulnerabilityDB.UpdateTrivy(ctx)
				return errors.Join(nvdErr, trivyErr)
			}
		case "keyserver_retry":
			callback = func() error {
				if pgpManager == nil {
					return nil
				}
				if _, _, err := pgpManager.PublicKey(); errors.Is(err, securitypgp.ErrNoKey) {
					return nil
				} else if err != nil {
					return err
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				results, err := pgpManager.RetryKeyservers(ctx, cfg.Web.Security.Keyservers)
				if err != nil {
					return err
				}
				return recordPGPKeyserverStatuses(ctx, databaseStore, results)
			}
		case "ip_block_cleanup":
			callback = func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, err := databaseStore.ExpireIPBlocks(ctx, time.Now().UTC())
				return err
			}
		case "backup_daily":
			callback = func() error {
				limits, err := service.ParseBackupLimits(cfg.Server.Restore)
				if err != nil {
					recordBackupFailure(logger, notifier, maintenanceRecipient, "backup_daily", err)
					return err
				}
				options := service.BackupOptions{Password: cfg.Server.Backup.EncryptionPassword, Retention: cfg.Server.Backup.Retention, Limits: limits, Compliance: complianceEnabled(cfg.Server.Compliance), ExternalTLS: map[string]string{"cert": cfg.Server.SSL.Cert, "key": cfg.Server.SSL.Key}, Audit: backupAuditCallback(logger), DiskThreshold: cfg.Server.Maintenance.Cleanup.DiskThreshold}
				_, err = service.CreateDailyBackupSet(Version, options)
				if err != nil {
					notifyBackupFailure(notifier, maintenanceRecipient, "backup_daily", err)
				}
				return err
			}
		case "backup_hourly":
			callback = func() error {
				limits, err := service.ParseBackupLimits(cfg.Server.Restore)
				if err != nil {
					recordBackupFailure(logger, notifier, maintenanceRecipient, "backup_hourly", err)
					return err
				}
				options := service.BackupOptions{Password: cfg.Server.Backup.EncryptionPassword, Retention: cfg.Server.Backup.Retention, Limits: limits, Compliance: complianceEnabled(cfg.Server.Compliance), ExternalTLS: map[string]string{"cert": cfg.Server.SSL.Cert, "key": cfg.Server.SSL.Key}, Audit: backupAuditCallback(logger), DiskThreshold: cfg.Server.Maintenance.Cleanup.DiskThreshold}
				_, err = service.CreateHourlyIncremental(Version, options)
				if err != nil {
					notifyBackupFailure(notifier, maintenanceRecipient, "backup_hourly", err)
				}
				return err
			}
		case "update_check":
			callback = func() error {
				_, err := service.CheckForUpdate(context.Background(), Version, cfg.Server.Update.Branch, buildEpoch())
				return err
			}
		case "log_rotation":
			callback = func() error {
				if err := logger.RotateDueNow(time.Now().UTC()); err != nil {
					return err
				}
				return cleanupOldLogArchives(dirs.Logs, cfg.Server.Maintenance.Cleanup.LogRetentionDays)
			}
		case "security_cleanup":
			callback = func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				retentionDays := cfg.Server.Security.Reports.RetentionDays
				if retentionDays < 1 {
					retentionDays = 365
				}
				now := time.Now().UTC()
				cutoff := now.AddDate(0, 0, -retentionDays).Format(time.RFC3339)
				auditRetention, retainAuditMirror := auditMirrorRetention(cfg.Server.Logging, cfg.Server.Compliance)
				if err := databaseStore.Write(ctx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, databaseStore.MapObjectNames(`DELETE FROM security_reports WHERE closed_at IS NOT NULL AND closed_at <= ?`), cutoff); err != nil {
						return err
					}
					if retainAuditMirror {
						_, err := tx.ExecContext(ctx, databaseStore.MapObjectNames(`DELETE FROM audit_log WHERE timestamp < ?`), now.Add(-auditRetention).Unix())
						return err
					}
					return nil
				}); err != nil {
					return err
				}
				oldKey := filepath.Join(dirs.Config, "security", "pgp.priv.old.asc.enc")
				if info, err := os.Stat(oldKey); err == nil && time.Since(info.ModTime()) >= 30*24*time.Hour {
					return os.Remove(oldKey)
				} else if err != nil && !os.IsNotExist(err) {
					return err
				}
				return nil
			}
		case "healthcheck_self":
			callback = func() error {
				healthPort, scheme := httpPort, "http"
				if healthPort == "" {
					healthPort, scheme = httpsPort, "https"
				}
				host := listenAddress
				if host == "::" || host == "0.0.0.0" {
					host = "127.0.0.1"
				}
				requestCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, scheme+"://"+net.JoinHostPort(host, healthPort)+"/api/v1/server/healthz", nil)
				if err != nil {
					return err
				}
				client := &http.Client{Timeout: 5 * time.Second}
				if scheme == "https" {
					client.Transport = httpclient.WrapServerTransport(&http.Transport{TLSClientConfig: &tls.Config{MinVersion: minTLSVersion, ServerName: cfg.Server.FQDN}})
				}
				response, err := client.Do(request)
				if err != nil {
					return err
				}
				defer func() { closeWithLog("health response body", response.Body.Close) }()
				if response.StatusCode != http.StatusOK {
					return serverCLIError("health_check_http", map[string]string{"status": strconv.Itoa(response.StatusCode)}, nil)
				}
				return nil
			}
		case "tor_health":
			callback = func() error {
				state := torManager.Status()
				if state.Running && state.State == "healthy" {
					return nil
				}
				return torManager.Restart()
			}
		case "i2p_health":
			callback = func() error {
				state := i2pManager.Status()
				if state.Running && (state.State == "running" || state.State == "healthy") {
					return nil
				}
				return i2pManager.Restart()
			}
		}
		if callback == nil {
			continue
		}
		retryDelay := time.Duration(0)
		if task.RetryDelay != "" {
			var err error
			retryDelay, err = time.ParseDuration(task.RetryDelay)
			if err != nil {
				return serverCLIError("register_scheduler_task", map[string]string{"name": name}, err)
			}
		}
		timeout, err := time.ParseDuration(task.Timeout)
		if err != nil {
			return serverCLIError("register_scheduler_task", map[string]string{"name": name}, err)
		}
		if err := schedulerRunner.RegisterTaskWithTimeout(name, task.Schedule, task.Enabled, task.RetryOnFail, retryDelay, timeout, callback); err != nil {
			_ = listener.Close()
			return serverCLIError("register_scheduler_task", map[string]string{"name": name}, err)
		}
	}
	appHandler = httpapp.NewHandlerWithDependencies(store, Version, buildStamp(), cfg.Server.RateLimit, cfg.Server.Token, databaseStore, ownerService, cfg.Server.BaseURL, cfg.Server.TrustedProxies, geoManager, geoip.Policy{Enabled: cfg.Server.GeoIP.Enabled, DenyCountries: cfg.Server.GeoIP.DenyCountries, AllowCountries: cfg.Server.GeoIP.AllowCountries}, httpapp.HandlerDependencies{Metrics: metricsRegistry, Notifications: notifier, Scheduler: schedulerRunner, I2P: i2pManager, Tor: torManager, Cache: cache, EncryptionKey: cfg.Server.EncryptionKey, BuildCommit: CommitID, BuildDate: BuildDate, Logger: logger, Blocklists: blocklistManager, VulnerabilityDB: vulnerabilityDB})
	appHandler = sslManager.GetHTTPHandler(appHandler)
	if closer, ok := appHandler.(interface{ Close() error }); ok {
		defer func() { closeWithLog("rate limiter", closer.Close) }()
	}
	server := &http.Server{
		Addr:              serverAddress,
		Handler:           appHandler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	var httpsServer *http.Server
	if httpsListener != nil {
		httpsServer = &http.Server{Addr: net.JoinHostPort(listenAddress, httpsPort), Handler: appHandler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	}
	serverErrors := make(chan error, 3)
	if err := torManager.Start(); err != nil {
		_ = listener.Close()
		return serverCLIError("start_tor", nil, err)
	}
	defer func() { closeWithLog("Tor manager", torManager.Close) }()
	if err := i2pManager.Start(); err != nil {
		_ = listener.Close()
		return serverCLIError("start_i2p", nil, err)
	}
	defer func() { closeWithLog("I2P manager", i2pManager.Close) }()
	if databaseMaintenance {
		go retryDatabase(appCtx, databaseStore, retryInterval, cfg.Server.Maintenance.SelfHealing.MaxAttempts, logger, notifier, maintenanceRecipient, cfg.Server.I18N.DefaultLanguage, maintenanceNotify, func() {
			if err := schedulerRunner.SyncStore(); err != nil {
				log.Printf("scheduler state reload after database recovery failed: %v", err)
			}
			schedulerRunner.Start()
		})
	} else {
		schedulerRunner.Start()
		go retryDatabase(appCtx, databaseStore, retryInterval, cfg.Server.Maintenance.SelfHealing.MaxAttempts, logger, notifier, maintenanceRecipient, cfg.Server.I18N.DefaultLanguage, maintenanceNotify, nil)
	}
	defer schedulerRunner.Stop()
	if token := config.TakeGeneratedOperatorTokenDisclosure(); token != "" {
		fmt.Printf("%s\n", serverCLIText("cli.server.operator_token", map[string]string{"token": token}))
	}
	servingListener := listener
	if tlsConfig != nil && httpsListener == nil {
		servingListener = tls.NewListener(listener, tlsConfig)
	}
	go func() {
		log.Print(serverCLIText("cli.server.listening", map[string]string{"version": Version, "address": server.Addr}))
		serverErrors <- server.Serve(servingListener)
	}()
	if httpsServer != nil {
		go func() {
			log.Print(serverCLIText("cli.server.listening", map[string]string{"version": Version, "address": httpsServer.Addr}))
			serverErrors <- httpsServer.Serve(tls.NewListener(httpsListener, tlsConfig))
		}()
	}
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			if backend := torManager.BackendListener(); backend != nil {
				if err := server.Serve(backend); err != nil && !isExpectedHTTPServerClose(err) {
					serverErrors <- serverCLIError("serve_tor_backend", nil, err)
				}
				return
			}
			select {
			case <-appCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(shutdown)
	select {
	case err := <-serverErrors:
		if err != nil && !isExpectedHTTPServerClose(err) {
			return serverCLIError("serve_http", nil, err)
		}
		return nil
	case <-shutdown:
	case <-serviceStop:
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		return serverCLIError("shutdown_http", nil, err)
	}
	if httpsServer != nil {
		if err := httpsServer.Shutdown(ctx); err != nil {
			return serverCLIError("shutdown_http", nil, err)
		}
	}
	if err := <-serverErrors; err != nil && !isExpectedHTTPServerClose(err) {
		return serverCLIError("serve_http", nil, err)
	}
	return nil
}

func installAuditMirror(store *database.Store) error {
	if store == nil {
		return errors.New("database is unavailable")
	}
	return logging.SetAuditMirror(func(record logging.AuditRecord) error {
		details, err := json.Marshal(record.Details)
		if err != nil {
			return err
		}
		var targetType, targetID string
		if record.Target != nil {
			targetType, targetID = record.Target.Type, record.Target.ID
		}
		var actorIP any
		if record.Actor.IP != "" {
			actorIP = record.Actor.IP
		}
		return store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(store.MapObjectNames(`INSERT INTO audit_log(level,category,action,actor_ip,target_type,target_id,details,success) VALUES(?,?,?,?,?,?,?,?)`), record.Severity, record.Category, record.Event, actorIP, targetType, targetID, string(details), record.Result == "success")
			return err
		})
	})
}

func retryDatabase(ctx context.Context, store *database.Store, interval time.Duration, maxAttempts int, logger *logging.Logger, notifier *notifications.Notifier, recipient, language string, notify config.MaintenanceNotifyConfig, recovered func()) {
	if store == nil {
		return
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			before, wasPending := store.SchemaMaintenance()
			if state, pending := store.SchemaMaintenance(); pending && state.Exhausted {
				return
			}
			retryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := store.Recover(retryCtx)
			cancel()
			after, isPending := store.SchemaMaintenance()
			if err != nil && isPending && !wasPending {
				recordMaintenanceAudit(logger, "server.maintenance_entered", after, 0, "success")
				if notify.OnEnter {
					sendMaintenanceNotice(notifier, recipient, language, after, "email.maintenance_events.entered", 0, "email.maintenance_actions.retrying")
				}
			}
			if err != nil && isPending && after.Exhausted && (!wasPending || !before.Exhausted) {
				recordMaintenanceExhausted(logger, notifier, recipient, language, after)
			}
			if err == nil && wasPending && !isPending {
				duration := time.Since(before.Since)
				log.Printf("database recovered; leaving maintenance mode")
				recordMaintenanceAudit(logger, "server.maintenance_exited", before, duration, "success")
				if notify.OnExit {
					sendMaintenanceNotice(notifier, recipient, language, before, "email.maintenance_events.exited", duration, "email.maintenance_actions.recovered")
				}
			}
			if err == nil {
				if recovered != nil {
					recovered()
					recovered = nil
				}
			}
			if state, pending := store.SchemaMaintenance(); pending && state.Exhausted {
				return
			}
			timer.Reset(interval)
		}
	}
}

func recordMaintenanceAudit(logger *logging.Logger, event string, state database.SchemaMaintenance, duration time.Duration, result string) {
	if logger == nil {
		return
	}
	severity := "info"
	if event == "server.self_healing_exhausted" {
		severity = "error"
	}
	details := map[string]any{"reason": state.Reason, "attempts": state.Attempts}
	if duration > 0 {
		details["duration"] = duration.Round(time.Second).String()
	}
	if err := logger.Audit(logging.AuditRecord{Event: event, Category: "system", Severity: severity, Actor: logging.Actor{Type: "system"}, Details: details, Reason: state.Reason, Result: result}); err != nil {
		log.Printf("maintenance audit write failed event=%s", event)
	}
}

func backupAuditCallback(logger *logging.Logger) func(string, string, map[string]any, string) error {
	return func(event, severity string, details map[string]any, result string) error {
		if logger == nil {
			return nil
		}
		return logger.Audit(logging.AuditRecord{Event: event, Category: "system", Severity: severity, Actor: logging.Actor{Type: "system"}, Details: details, Result: result})
	}
}

func recordBackupFailure(logger *logging.Logger, notifier *notifications.Notifier, recipient, task string, cause error) {
	if logger != nil {
		if err := logger.Audit(logging.AuditRecord{Event: "backup.failed", Category: "system", Severity: "error", Actor: logging.Actor{Type: "system"}, Details: map[string]any{"task": task, "error": cause.Error()}, Reason: cause.Error(), Result: "failure"}); err != nil {
			log.Printf("backup audit write failed event=backup.failed")
		}
	}
	notifyBackupFailure(notifier, recipient, task, cause)
}

func notifyBackupFailure(notifier *notifications.Notifier, recipient, task string, cause error) {
	if notifier == nil || strings.TrimSpace(recipient) == "" || !notifier.Status().Enabled {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := notifier.SendTemplate(ctx, "backup_failed", recipient, map[string]string{"filename": task, "error": cause.Error()}); err != nil {
		log.Printf("backup failure notification delivery failed task=%s", task)
	}
}

func recordMaintenanceExhausted(logger *logging.Logger, notifier *notifications.Notifier, recipient, language string, state database.SchemaMaintenance) {
	recordMaintenanceAudit(logger, "server.self_healing_exhausted", state, 0, "failure")
	sendMaintenanceNotice(notifier, recipient, language, state, "email.maintenance_events.exhausted", 0, "email.maintenance_actions.operator_required")
}

func sendMaintenanceNotice(notifier *notifications.Notifier, recipient, language string, state database.SchemaMaintenance, eventKey string, duration time.Duration, actionKey string) {
	if notifier == nil || recipient == "" || !notifier.Status().Enabled {
		return
	}
	if normalized := i18n.Normalize(language); normalized == "" {
		language = "en"
	} else {
		language = normalized
	}
	values := map[string]string{
		"event":    i18n.Translate(language, eventKey),
		"reason":   state.Reason,
		"duration": duration.Round(time.Second).String(),
		"attempts": fmt.Sprint(state.Attempts),
		"action":   i18n.Translate(language, actionKey),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := notifier.SendTemplate(ctx, "maintenance_notice", recipient, values); err != nil {
		log.Printf("maintenance email delivery failed event=%s", eventKey)
	}
}

func resolveI2PEnabled(configValue, flagSet, flagValue bool, envValue string, envSet bool) (bool, error) {
	if flagSet {
		return flagValue, nil
	}
	if !envSet {
		return configValue, nil
	}
	return config.ParseBoolOrDefault("I2P_ENABLED", envValue, configValue), nil
}

func parseServerPorts(configured string, sslEnabled bool) (httpPort, httpsPort string, err error) {
	parts := strings.Split(strings.TrimSpace(configured), ",")
	if len(parts) > 2 {
		return "", "", fmt.Errorf("server.port must contain one port or an HTTP,HTTPS pair")
	}
	for index := range parts {
		parts[index] = strings.TrimSpace(parts[index])
		if parts[index] == "" {
			return "", "", fmt.Errorf("server.port contains an empty port")
		}
	}
	if len(parts) == 2 {
		return parts[0], parts[1], nil
	}
	if parts[0] == "443" || sslEnabled {
		return "", parts[0], nil
	}
	return parts[0], "", nil
}

func resolveListenSettings(configAddress, configPort, flagAddress, flagPort, envAddress, envPort string) (string, string, bool) {
	address := configAddress
	if envAddress != "" {
		address = strings.Trim(envAddress, "[]")
	}
	if flagAddress != "" {
		address = flagAddress
	}
	if address == "" {
		address = "::"
	}

	port := configPort
	if envPort != "" {
		port = envPort
	}
	if flagPort != "" {
		port = flagPort
	}
	generatedPort := configPort == "" && envPort == "" && flagPort == ""
	return address, port, generatedPort
}

func configuredListenAddress(configFile string) (string, string, error) {
	address, port := "127.0.0.1", "8080"
	data, err := os.ReadFile(configFile)
	if err != nil && !os.IsNotExist(err) {
		return "", "", serverCLIError("read_status_config", nil, err)
	}
	var values struct {
		Server struct {
			Address string `yaml:"address"`
			Port    string `yaml:"port"`
		} `yaml:"server"`
	}
	if len(data) > 0 {
		if err := yaml.Unmarshal(data, &values); err != nil {
			return address, port, nil
		}
	}
	address, port, _ = resolveListenSettings(values.Server.Address, values.Server.Port, "", "", os.Getenv("LISTEN"), os.Getenv("PORT"))
	if address == "" {
		address = "127.0.0.1"
	}
	if port == "" {
		port = "8080"
	}
	if address == "0.0.0.0" {
		address = "127.0.0.1"
	}
	if address == "::" {
		address = "127.0.0.1"
	}
	return address, port, nil
}

func configuredServerLanguage(configFile, fallback string) string {
	language, configured := serverLanguageFromFile(configFile)
	dropInDirectory := filepath.Join(filepath.Dir(configFile), "server.d")
	if _, err := os.Stat(dropInDirectory); os.IsNotExist(err) {
		dropInDirectory = filepath.Join(filepath.Dir(configFile), "yaml.d")
	}
	entries, err := os.ReadDir(dropInDirectory)
	if err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			name := entry.Name()
			extension := strings.ToLower(filepath.Ext(name))
			if strings.HasPrefix(name, ".") || entry.IsDir() || (extension != ".yml" && extension != ".yaml") {
				continue
			}
			info, infoErr := os.Stat(filepath.Join(dropInDirectory, name))
			if infoErr != nil || !info.Mode().IsRegular() {
				continue
			}
			if nextLanguage, found := serverLanguageFromFile(filepath.Join(dropInDirectory, name)); found {
				language, configured = nextLanguage, true
			}
		}
	}
	if configured {
		return language
	}
	return fallback
}

func serverLanguageFromFile(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var values map[string]interface{}
	if err := yaml.Unmarshal(data, &values); err != nil {
		return "", false
	}
	i18nValues, ok := values["i18n"].(map[string]interface{})
	if !ok {
		server, serverOK := values["server"].(map[string]interface{})
		if serverOK {
			i18nValues, ok = server["i18n"].(map[string]interface{})
		}
	}
	if !ok {
		return "", false
	}
	value, configured := i18nValues["default_language"]
	if !configured {
		return "", false
	}
	language, ok := value.(string)
	if !ok {
		return "en", true
	}
	if normalized := i18n.Normalize(language); normalized != "" {
		return normalized, true
	}
	return "en", true
}

func checkServerStatus(address, port string, languages ...string) (string, error) {
	if err := validateListenAddress(address, port); err != nil {
		return "", serverCLIError("invalid_status_address", nil, err)
	}
	client := http.Client{Timeout: 3 * time.Second}
	request, err := http.NewRequest(http.MethodGet, "http://"+net.JoinHostPort(address, port)+"/server/healthz", nil)
	if err != nil {
		return "", serverCLIError("create_status_request", nil, err)
	}
	request.Header.Set("Accept", "text/plain")
	if len(languages) > 0 && i18n.Normalize(languages[0]) != "" {
		request.Header.Set("Accept-Language", i18n.Normalize(languages[0]))
	}
	response, err := client.Do(request)
	if err != nil {
		return "", serverCLIError("server_unhealthy", nil, err)
	}
	defer func() { closeWithLog("server health response body", response.Body.Close) }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return "", serverCLIError("read_server_health_response", nil, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", serverCLIError("server_unhealthy_http", map[string]string{"status": strconv.Itoa(response.StatusCode)}, nil)
	}
	statusBody := strings.TrimSpace(string(body))
	if healthStatus, found := statusLine(statusBody); found && healthStatus != "healthy" && healthStatus != i18n.Translate(serverCLILanguage, "health.status.healthy") {
		message := serverCLIText("cli.server.errors.server_unhealthy", nil)
		for _, status := range []string{"degraded", "unhealthy", "maintenance", "shutting_down", "starting", "restart_required"} {
			localized := i18n.Translate(serverCLILanguage, "health.status."+status)
			if healthStatus == status || strings.EqualFold(healthStatus, localized) {
				message += ": " + localized
				break
			}
		}
		return "", errors.New(message)
	}
	if len(statusBody) == 0 {
		return serverCLIText("cli.server.status_ok", nil), nil
	}
	return statusBody, nil
}

func statusLine(body string) (string, bool) {
	for _, line := range strings.Split(body, "\n") {
		key, value, found := strings.Cut(line, ":")
		if found && strings.EqualFold(strings.TrimSpace(key), "status") {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

func commandHelp(args []string, commands ...string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		next := args[i+1]
		if next != "--help" && next != "-h" && next != "help" {
			continue
		}
		for _, command := range commands {
			if args[i] == "--"+command {
				return command, true
			}
		}
	}
	return "", false
}

func printCommandHelp(command string) {
	switch command {
	case "shell":
		_ = serverShellOutput("help", nil, filepath.Base(os.Args[0]), nil, os.Stdout)
	case "service":
		installed, state, autoStart, pid := service.Status()
		binary := filepath.Base(os.Args[0])
		fmt.Println(serverCLIText("cli.server.command_help.service", map[string]string{"binary": binary}))
		fmt.Println(serverCLIText("cli.server.service_status", map[string]string{"installed": localServiceState(installed), "state": localServiceState(state), "auto_start": localServiceState(autoStart)}))
		if pid != "" {
			fmt.Println(serverCLIText("cli.server.service_pid", map[string]string{"pid": pid}))
		}
	case "maintenance":
		fmt.Println(serverCLIText("cli.server.command_help.maintenance_title", nil))
		fmt.Println(serverCLIText("cli.server.command_help.maintenance", map[string]string{"binary": filepath.Base(os.Args[0])}))
	case "update":
		fmt.Println(serverCLIText("cli.server.command_help.update_title", nil))
		fmt.Println(serverCLIText("cli.server.command_help.update", map[string]string{"binary": filepath.Base(os.Args[0])}))
	default:
		fmt.Println(serverCLIText("cli.server.command_help.unavailable", map[string]string{"binary": filepath.Base(os.Args[0]), "command": command}))
	}
}

func localServiceState(value string) string {
	key := strings.ToLower(strings.TrimSpace(value))
	switch key {
	case "installed":
		return serverCLIText("cli.server.service_state.installed", nil)
	case "not installed":
		return serverCLIText("cli.server.service_state.not_installed", nil)
	case "running":
		return serverCLIText("cli.server.service_state.running", nil)
	case "stopped":
		return serverCLIText("cli.server.service_state.stopped", nil)
	case "enabled":
		return serverCLIText("cli.server.service_state.enabled", nil)
	case "disabled":
		return serverCLIText("cli.server.service_state.disabled", nil)
	default:
		return value
	}
}

func runServiceCommand(action string) error {
	service.SetLanguage(serverCLILanguage)
	if service.RequiresElevation(action) {
		if !service.CanEscalate() {
			return serverCLIError("service_elevation_unavailable", nil, nil)
		}
		fmt.Fprintln(os.Stderr, serverCLIText("cli.server.service_elevation_prompt", nil))
		if !confirmYes() {
			return serverCLIError("service_elevation_declined", nil, nil)
		}
		return service.ExecElevated(os.Args)
	}
	switch action {
	case "help":
		printCommandHelp("service")
		return nil
	case "start":
		if err := service.Start(); err != nil {
			return serverCLIError("service_start_failed", nil, err)
		}
		return nil
	case "stop":
		if err := service.Stop(); err != nil {
			return serverCLIError("service_stop_failed", nil, err)
		}
		return nil
	case "restart":
		if err := service.Restart(); err != nil {
			return serverCLIError("service_restart_failed", nil, err)
		}
		return nil
	case "reload":
		if err := service.Reload(); err != nil {
			return serverCLIError("service_reload_failed", nil, err)
		}
		return nil
	case "install":
		dirs := paths.GetDirectories()
		if err := paths.EnsureDirectories(dirs); err != nil {
			return serverCLIError("create_service_directories", nil, err)
		}
		if err := service.EnsureRuntimeAccount(dirs.Data); err != nil {
			return serverCLIError("service_account_setup_failed", nil, err)
		}
		if err := service.Install(); err != nil {
			return serverCLIError("service_install_failed", nil, err)
		}
		if err := service.Start(); err != nil {
			return serverCLIError("service_start_failed", nil, err)
		}
		return nil
	case "disable":
		if err := service.Disable(); err != nil {
			return serverCLIError("service_disable_failed", nil, err)
		}
		return nil
	case "uninstall":
		if !confirmServiceUninstall() {
			return serverCLIError("service_uninstall_cancelled", nil, nil)
		}
		if err := service.Uninstall(); err != nil {
			return serverCLIError("service_uninstall_failed", nil, err)
		}
		dirs := paths.GetDirectories()
		if err := service.RemoveManagedServiceAccount(dirs.Data); err != nil {
			return serverCLIError("remove_service_account", nil, err)
		}
		for _, directory := range []string{dirs.Config, dirs.Data, dirs.Cache, dirs.Logs, dirs.Backup, filepath.Dir(dirs.PID)} {
			if directory == "" {
				continue
			}
			if err := os.RemoveAll(directory); err != nil {
				return serverCLIError("remove_service_data", map[string]string{"directory": directory}, err)
			}
		}
		fmt.Println(serverCLIText("cli.server.service_uninstalled", map[string]string{"binary_path": service.GetBinaryPath()}))
		return nil
	default:
		return serverCLIError("unknown_service_action", map[string]string{"action": action, "binary": filepath.Base(os.Args[0])}, nil)
	}
}

func confirmServiceUninstall() bool {
	fmt.Fprintln(os.Stderr, serverCLIText("cli.server.uninstall_prompt", nil))
	return confirmYes()
}

func confirmYes() bool {
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return err == nil && strings.EqualFold(strings.TrimSpace(answer), "y")
}

func confirmTypedYes() bool {
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return err == nil && strings.TrimSpace(answer) == "yes"
}

func syncDNSValidationState(ctx context.Context, store *database.Store, provider string, credentials map[string]string) error {
	if store == nil {
		return errors.New("database is unavailable")
	}
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(strings.ToLower(strings.TrimSpace(provider))))
	_, _ = hasher.Write([]byte{0})
	keys := make([]string, 0, len(credentials))
	for name := range credentials {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for _, name := range keys {
		_, _ = hasher.Write([]byte(name))
		_, _ = hasher.Write([]byte{0})
		_, _ = hasher.Write([]byte(credentials[name]))
		_, _ = hasher.Write([]byte{0})
	}
	fingerprint := hex.EncodeToString(hasher.Sum(nil))
	reader, err := store.Read(ctx)
	if err != nil {
		return err
	}
	var previous string
	err = reader.QueryRowContext(ctx, store.MapObjectNames(`SELECT value FROM server_state WHERE key='dns_credentials_fingerprint'`)).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if previous == fingerprint {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, store.MapObjectNames(`DELETE FROM app_secrets WHERE name='dns_validated_at'`)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO server_state(key,value,updated_at) VALUES('dns_credentials_fingerprint',?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`), fingerprint, now)
		return err
	})
}

func markDNSCredentialValidated(ctx context.Context, store *database.Store) error {
	if store == nil {
		return errors.New("database is unavailable")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO app_secrets(name,value,updated_at) VALUES('dns_validated_at',?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`), now, now)
		return err
	})
}

func buildStamp() string {
	version := strings.TrimSpace(Version)
	if version == "" {
		version = "dev"
	}
	commit := strings.TrimSpace(CommitID)
	if commit == "" || commit == "unknown" {
		return version
	}
	return version + "-" + commit
}

func tokenCookieDuration(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	for suffix, multiplier := range map[string]time.Duration{"y": 365 * 24 * time.Hour, "w": 7 * 24 * time.Hour, "d": 24 * time.Hour} {
		if strings.HasSuffix(value, suffix) {
			count, err := strconv.Atoi(strings.TrimSuffix(value, suffix))
			if err != nil || count < 1 {
				return 0, serverCLIError("invalid_cookie_lifetime", map[string]string{"value": value}, nil)
			}
			return time.Duration(count) * multiplier, nil
		}
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, serverCLIError("invalid_cookie_lifetime", map[string]string{"value": value}, nil)
	}
	return duration, nil
}

func validateListenAddress(address, port string) error {
	if address == "" {
		return serverCLIError("empty_bind_address", nil, nil)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return serverCLIError("invalid_port_range", nil, nil)
	}
	return nil
}
