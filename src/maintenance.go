package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/contact"
	"github.com/apimgr/quotes/src/database"
	notifications "github.com/apimgr/quotes/src/notification"
	"github.com/apimgr/quotes/src/overlay"
	"github.com/apimgr/quotes/src/paths"
	"github.com/apimgr/quotes/src/securitypgp"
	"github.com/apimgr/quotes/src/service"
	"golang.org/x/term"
)

func runMaintenance(args []string, explicitConfig string, assumeYes ...bool) error {
	service.SetLanguage(serverCLILanguage)
	if len(args) == 0 {
		return serverCLIError("maintenance_command_required", map[string]string{"binary": filepath.Base(os.Args[0])}, nil)
	}
	dirs := paths.GetDirectories()
	configPath := explicitConfig
	if configPath == "" {
		configPath = filepath.Join(dirs.Config, "server.yml")
	}
	switch args[0] {
	case "backup":
		filename := ""
		includeSSL, includeData := false, false
		for _, argument := range args[1:] {
			switch argument {
			case "--include-ssl":
				includeSSL = true
			case "--include-data":
				includeData = true
			default:
				if filename != "" {
					return serverCLIError("maintenance_usage_backup", map[string]string{"binary": filepath.Base(os.Args[0])}, nil)
				}
				filename = argument
			}
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			return maintenanceFailure(err)
		}
		limits, err := service.ParseBackupLimits(cfg.Server.Restore)
		if err != nil {
			return maintenanceFailure(err)
		}
		options := service.BackupOptions{Password: cfg.Server.Backup.EncryptionPassword, Retention: cfg.Server.Backup.Retention, Limits: limits, Compliance: complianceEnabled(cfg.Server.Compliance), ExternalTLS: map[string]string{"cert": cfg.Server.SSL.Cert, "key": cfg.Server.SSL.Key}}
		created, err := service.CreateBackupWithOptions(filename, includeSSL, includeData, Version, options)
		if err != nil {
			return maintenanceFailure(err)
		}
		fmt.Println(serverCLIText("cli.server.maintenance.backup_created", map[string]string{"path": created}))
		return nil
	case "restore":
		if len(args) != 2 {
			return serverCLIError("maintenance_usage_restore", map[string]string{"binary": filepath.Base(os.Args[0])}, nil)
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			return maintenanceFailure(err)
		}
		if err := authorizeMaintenance(cfg.Server.Token, dirs.Database, true, "cli.server.maintenance.confirm_restore"); err != nil {
			return maintenanceFailure(err)
		}
		limits, err := service.ParseBackupLimits(cfg.Server.Restore)
		if err != nil {
			return maintenanceFailure(err)
		}
		backupPassword := ""
		if strings.HasSuffix(strings.ToLower(args[1]), ".enc") {
			backupPassword, err = readBackupPassword()
			if err != nil {
				return maintenanceFailure(err)
			}
		}
		manifest, err := service.VerifyBackupWithPasswordAndLimits(args[1], backupPassword, limits)
		if err != nil {
			return serverCLIError("maintenance_verify_backup", nil, err)
		}
		if manifest.AppVersion != "" && manifest.AppVersion != Version {
			fmt.Fprintln(os.Stderr, serverCLIText("cli.server.maintenance.backup_version_warning", map[string]string{"backup_version": manifest.AppVersion, "current_version": Version}))
		}
		pidRunning, pid, err := paths.CheckPIDFile(dirs.PID)
		if err != nil {
			return maintenanceFailure(err)
		}
		installed, state, _, _ := service.Status()
		if pidRunning || (installed == "installed" && state == "running") {
			if pid != 0 {
				return serverCLIError("maintenance_stop_server_pid", map[string]string{"pid": strconv.Itoa(pid)}, nil)
			}
			return serverCLIError("maintenance_stop_service", nil, nil)
		}
		return service.RestoreBackupAuthorizedWithPasswordAndLimits(args[1], true, backupPassword, limits)
	case "mode":
		if len(args) != 2 {
			return maintenanceExitError{code: 2, err: serverCLIError("maintenance_usage_mode", map[string]string{"binary": filepath.Base(os.Args[0])}, nil)}
		}
		if args[1] != "production" && args[1] != "development" && args[1] != "debug" {
			return maintenanceExitError{code: 2, err: serverCLIError("maintenance_usage_mode", map[string]string{"binary": filepath.Base(os.Args[0])}, nil)}
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			return maintenanceFailure(err)
		}
		if err := authorizeMaintenance(cfg.Server.Token, dirs.Database, false, "cli.server.maintenance.operator_token_prompt"); err != nil {
			return maintenanceFailure(err)
		}
		if err := config.SetMode(configPath, args[1]); err != nil {
			return maintenanceFailure(err)
		}
		fmt.Println(serverCLIText("cli.server.maintenance.mode_updated", map[string]string{"mode": args[1]}))
		return nil
	case "setup":
		if len(args) != 1 {
			return serverCLIError("maintenance_usage_setup", map[string]string{"binary": filepath.Base(os.Args[0])}, nil)
		}
		firstRun, err := databaseIsEmpty(filepath.Join(dirs.Database, "server.db"))
		if err != nil {
			return serverCLIError("maintenance_check_database", nil, err)
		}
		if !firstRun && !service.IsElevated() {
			return serverCLIError("maintenance_setup_already_complete", nil, nil)
		}
		if !firstRun {
			fmt.Fprintln(os.Stderr, serverCLIText("cli.server.maintenance.setup_confirmation", nil))
			if !confirmTypedYes() {
				return serverCLIError("maintenance_setup_cancelled", nil, nil)
			}
		}
		return config.Reset(configPath)
	case "update":
		return runUpdateMaintenance(args[1:], configPath)
	case "scheduler":
		return runSchedulerMaintenance(args[1:], configPath, dirs.Database)
	case "security":
		return runSecurityMaintenance(args[1:], configPath, dirs.Database)
	case "email":
		return runEmailMaintenance(args[1:], configPath, dirs.Database)
	case "pgp":
		return runPGPMaintenance(args[1:], configPath, dirs.Database)
	case "tor":
		confirmed := len(assumeYes) > 0 && assumeYes[0]
		return runTorMaintenance(args[1:], configPath, dirs, confirmed)
	default:
		return serverCLIError("maintenance_unavailable", map[string]string{"command": args[0]}, nil)
	}
}

func runTorMaintenance(args []string, configPath string, dirs paths.Directories, assumeYes bool) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: %s --maintenance tor <status|validate|restart|regenerate|vanity start|vanity stop|vanity apply|import-keys>", filepath.Base(os.Args[0]))
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return maintenanceFailure(err)
	}
	if err := authorizeMaintenance(cfg.Server.Token, dirs.Database, false, "cli.server.maintenance.operator_token_prompt"); err != nil {
		return maintenanceFailure(err)
	}
	operation := args[0]
	endpoint, method := "", http.MethodPost
	var request map[string]any
	var destructive bool
	switch operation {
	case "status":
		if len(args) != 1 {
			return fmt.Errorf("usage: %s --maintenance tor status", filepath.Base(os.Args[0]))
		}
		endpoint, method = "/server/tor/status", http.MethodGet
	case "validate":
		if len(args) != 1 {
			return fmt.Errorf("usage: %s --maintenance tor validate", filepath.Base(os.Args[0]))
		}
		endpoint = "/server/tor/validate"
	case "restart":
		if len(args) != 1 {
			return fmt.Errorf("usage: %s --maintenance tor restart", filepath.Base(os.Args[0]))
		}
		endpoint = "/server/tor/restart"
	case "regenerate":
		if len(args) != 1 && !(len(args) == 2 && args[1] == "--yes") {
			return fmt.Errorf("usage: %s --maintenance tor regenerate [--yes]", filepath.Base(os.Args[0]))
		}
		endpoint, destructive = "/server/tor/regenerate", true
	case "vanity":
		if len(args) < 2 {
			return fmt.Errorf("usage: %s --maintenance tor vanity <start|stop|apply>", filepath.Base(os.Args[0]))
		}
		switch args[1] {
		case "start":
			var body struct {
				Prefix  string `json:"prefix"`
				Workers int    `json:"workers,omitempty"`
			}
			for index := 2; index < len(args); index++ {
				switch args[index] {
				case "--prefix":
					index++
					if index >= len(args) {
						return fmt.Errorf("--prefix requires a value")
					}
					body.Prefix = args[index]
				case "--workers":
					index++
					if index >= len(args) {
						return fmt.Errorf("--workers requires a value")
					}
					workers, err := strconv.Atoi(args[index])
					if err != nil {
						return fmt.Errorf("--workers must be an integer")
					}
					body.Workers = workers
				default:
					return fmt.Errorf("unknown vanity start argument %q", args[index])
				}
			}
			if body.Prefix == "" {
				return fmt.Errorf("vanity start requires --prefix")
			}
			request = map[string]any{"prefix": body.Prefix}
			if body.Workers != 0 {
				request["workers"] = body.Workers
			}
			endpoint = "/server/tor/vanity/start"
		case "stop":
			if len(args) != 2 {
				return fmt.Errorf("usage: %s --maintenance tor vanity stop", filepath.Base(os.Args[0]))
			}
			endpoint = "/server/tor/vanity/stop"
		case "apply":
			if len(args) < 2 || len(args) > 4 || (len(args) == 3 && strings.HasPrefix(args[2], "-") && args[2] != "--yes") || (len(args) == 4 && args[3] != "--yes") {
				return fmt.Errorf("usage: %s --maintenance tor vanity apply [address] [--yes]", filepath.Base(os.Args[0]))
			}
			request = map[string]any{"confirm": true}
			if len(args) >= 3 && args[2] != "--yes" {
				request["address"] = args[2]
			}
			endpoint, destructive = "/server/tor/vanity/apply", true
		default:
			return fmt.Errorf("unknown Tor vanity operation %q", args[1])
		}
	case "import-keys":
		if len(args) < 2 || len(args) > 3 || (len(args) == 3 && args[2] != "--yes") {
			return fmt.Errorf("usage: %s --maintenance tor import-keys <path> [--yes]", filepath.Base(os.Args[0]))
		}
		request = map[string]any{"path": args[1], "confirm": true}
		endpoint, destructive = "/server/tor/import-keys", true
	default:
		return fmt.Errorf("unknown Tor operation %q", operation)
	}
	running, _, pidErr := paths.CheckPIDFile(dirs.PID)
	if pidErr != nil {
		return pidErr
	}
	if destructive && !assumeYes && !hasArgument(args, "--yes") {
		fmt.Fprintln(os.Stderr, "This operation replaces or permanently changes the Tor onion identity. Type yes to continue:")
		if !confirmTypedYes() {
			return errors.New("tor operation cancelled")
		}
	}
	if destructive {
		if request == nil {
			request = make(map[string]any)
		}
		request["confirm"] = true
	}
	address, port, err := configuredListenAddress(configPath)
	if err != nil {
		return err
	}
	result, err := requestTorControl(address, port, method, endpoint, request)
	if err != nil {
		if operation == "status" {
			return printTorDiskStatus(dirs)
		}
		if operation == "validate" {
			return printTorDiskValidation(cfg, dirs)
		}
		if !running {
			return errors.New("no running server detected — start the server first")
		}
		return fmt.Errorf("no running server detected — start the server first: %w", err)
	}
	if operation == "validate" {
		var validation struct {
			Valid bool `json:"valid"`
		}
		if err := json.Unmarshal(result, &validation); err == nil && !validation.Valid {
			fmt.Println(string(result))
			return errors.New("tor configuration is invalid")
		}
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, result, "", "  "); err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, pretty.String())
	return err
}

func hasArgument(args []string, value string) bool {
	for _, argument := range args {
		if argument == value {
			return true
		}
	}
	return false
}

func requestTorControl(address, port, method, endpoint string, payload map[string]any) (json.RawMessage, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, "http://"+net.JoinHostPort(address, port)+endpoint, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := http.Client{Timeout: 15 * time.Minute}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { closeWithLog("Tor control response body", response.Body.Close) }()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var envelope struct {
		OK      bool            `json:"ok"`
		Data    json.RawMessage `json:"data"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("invalid Tor control response")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || !envelope.OK {
		return nil, fmt.Errorf("%s: %s", envelope.Error, envelope.Message)
	}
	return envelope.Data, nil
}

func printTorDiskStatus(dirs paths.Directories) error {
	hostname, _ := os.ReadFile(filepath.Join(dirs.Data, "tor", "site", "hostname"))
	vanity := map[string]any{"state": "idle"}
	entries, _ := os.ReadDir(filepath.Join(dirs.Data, "tor", "vanity"))
	candidates := []string{}
	for _, entry := range entries {
		if entry.IsDir() && validTorAddressName(entry.Name()) {
			candidates = append(candidates, entry.Name()+".onion")
		}
	}
	if len(candidates) > 0 {
		vanity = map[string]any{"state": "found", "candidates": candidates}
	}
	data := map[string]any{"running": false, "version": "unknown", "bootstrap_percent": 0, "circuit_established": false, "vanity": vanity}
	if address := strings.TrimSpace(string(hostname)); address != "" {
		data["onion_address"] = address
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(encoded))
	return err
}

func validTorAddressName(value string) bool {
	if len(value) != 56 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') && !(character >= '2' && character <= '7') {
			return false
		}
	}
	return true
}

func printTorDiskValidation(cfg *config.Config, dirs paths.Directories) error {
	problems := overlay.ValidateTorConfig(cfg.Server.Tor.Binary, filepath.Join(dirs.Config, "tor", "torrc"))
	data := map[string]any{"valid": len(problems) == 0, "errors": problems}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(encoded))
	if err == nil && len(problems) > 0 {
		return errors.New("tor configuration is invalid")
	}
	return err
}

func runPGPMaintenance(args []string, configPath, databaseDir string) error {
	if len(args) == 0 {
		return serverCLIError("maintenance_usage_pgp", nil, nil)
	}
	store, err := openAuthorizedMaintenanceDB(configPath, databaseDir)
	if err != nil {
		return maintenanceFailure(err)
	}
	defer func() { closeWithLog("maintenance database", store.Close) }()
	installationSecret, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		return serverCLIError("maintenance_load_installation_secret", nil, err)
	}
	defer clear(installationSecret)
	manager, err := securitypgp.New(filepath.Join(paths.GetDirectories().Config, "security"), installationSecret)
	if err != nil {
		return maintenanceFailure(err)
	}
	defer manager.Close()
	switch args[0] {
	case "generate":
		if len(args) != 1 {
			return serverCLIError("maintenance_usage_pgp_generate", nil, nil)
		}
		name := strings.TrimSpace(config.Get().Server.Branding.Title)
		if name == "" {
			name = "Quotes"
		}
		address := strings.TrimSpace(config.Get().Server.Contact.Security.Email)
		if address == "" {
			return serverCLIError("maintenance_security_email_required", nil, nil)
		}
		metadata, err := manager.Generate(name+" Security", address, time.Now())
		if err != nil {
			return maintenanceFailure(err)
		}
		if err := config.SetPublishPGPKey(configPath, true); err != nil {
			return serverCLIError("maintenance_keypair_publish_enable", nil, err)
		}
		fmt.Println(serverCLIText("cli.server.maintenance.security_key_generated", map[string]string{"fingerprint": metadata.Fingerprint}))
		return nil
	case "export":
		if len(args) < 2 || args[1] != "public" || len(args) > 3 {
			return serverCLIError("maintenance_usage_pgp_export", nil, nil)
		}
		key, metadata, err := manager.PublicKey()
		if err != nil {
			return maintenanceFailure(err)
		}
		if len(args) == 2 || args[2] == "-" {
			_, err = os.Stdout.Write(key)
			return maintenanceFailure(err)
		}
		file, err := os.OpenFile(args[2], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return maintenanceFailure(err)
		}
		if _, err := file.Write(key); err != nil {
			_ = file.Close()
			_ = os.Remove(args[2])
			return maintenanceFailure(err)
		}
		if err := file.Close(); err != nil {
			return maintenanceFailure(err)
		}
		fmt.Fprintln(os.Stderr, serverCLIText("cli.server.maintenance.pgp_exported", map[string]string{"fingerprint": metadata.Fingerprint, "path": args[2]}))
		return nil
	case "delete":
		if len(args) != 1 {
			return serverCLIError("maintenance_usage_pgp_delete", nil, nil)
		}
		fmt.Fprintln(os.Stderr, serverCLIText("cli.server.maintenance.pgp_delete_confirmation", nil))
		answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil || strings.TrimSpace(answer) != "DELETE" {
			return serverCLIError("maintenance_pgp_delete_cancelled", nil, nil)
		}
		if err := manager.Delete(); err != nil {
			return maintenanceFailure(err)
		}
		return config.SetPublishPGPKey(configPath, false)
	default:
		return serverCLIError("maintenance_unknown_pgp_action", map[string]string{"action": args[0]}, nil)
	}
}

type maintenanceExitError struct {
	code int
	err  error
}

func (e maintenanceExitError) Error() string { return e.err.Error() }
func (e maintenanceExitError) Unwrap() error { return e.err }
func (e maintenanceExitError) ExitCode() int { return e.code }

func runEmailMaintenance(args []string, configPath, databaseDir string) error {
	if len(args) == 0 || args[0] != "test" {
		return serverCLIError("maintenance_usage_email_test", nil, nil)
	}
	recipient, dryRun := "", false
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--dry-run":
			dryRun = true
		case "--to":
			if i+1 >= len(args) {
				return serverCLIError("maintenance_email_recipient_required", nil, nil)
			}
			i++
			recipient = strings.TrimSpace(args[i])
		default:
			return serverCLIError("maintenance_email_unknown_option", map[string]string{"option": args[i]}, nil)
		}
	}
	store, err := openAuthorizedMaintenanceDB(configPath, databaseDir)
	if err != nil {
		return maintenanceFailure(err)
	}
	defer func() { closeWithLog("maintenance database", store.Close) }()
	cfg, err := config.Load(configPath)
	if err != nil {
		return maintenanceFailure(err)
	}
	mail := cfg.Server.Notifications.Email
	templateDir := filepath.Dir(configPath)
	if recipient == "" {
		recipient = strings.TrimSpace(mail.ReplyTo)
	}
	if !dryRun && recipient == "" {
		return serverCLIError("maintenance_email_test_recipient_config", nil, nil)
	}
	sample := map[string]string{"app_name": "Quotes", "app_url": "https://quotes.example.com", "fqdn": "quotes.example.com", "ip": "192.168.1.100", "timestamp": time.Now().UTC().Format(time.RFC1123Z), "notification_reply_to": mail.ReplyTo}
	if dryRun {
		previews, problems := notifications.PreviewTemplates(templateDir, sample, cfg.Server.I18N.DefaultLanguage)
		for _, problem := range problems {
			fmt.Fprintln(os.Stderr, problem)
		}
		for _, preview := range previews {
			fmt.Println(serverCLIText("cli.server.maintenance.email_preview", map[string]string{"name": preview.Name, "subject_label": serverCLIText("cli.server.maintenance.email_subject_label", nil), "subject": preview.Subject, "body": preview.Body}))
		}
		if len(problems) != 0 {
			return maintenanceExitError{code: 65, err: errors.New(serverCLIText("cli.server.maintenance.email_validation_errors", map[string]string{"count": strconv.Itoa(len(problems))}))}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	notifier, err := notifications.Start(ctx, notifications.Config{SMTP: notifications.SMTPConfig{Host: mail.SMTP.Host, Port: mail.SMTP.Port, Username: mail.SMTP.Username, Password: mail.SMTP.Password, TLS: mail.SMTP.TLS}, FromName: mail.From.Name, FromEmail: mail.From.Email, ReplyTo: mail.ReplyTo, AppName: "Quotes", AppURL: cfg.Server.BaseURL, FQDN: cfg.Server.FQDN, ConfigDir: templateDir, Language: cfg.Server.I18N.DefaultLanguage}, nil)
	if err != nil {
		return maintenanceFailure(err)
	}
	defer func() { closeWithLog("notification service", notifier.Close) }()
	if !notifier.Status().Enabled {
		return notifications.ErrDisabled
	}
	message, err := notifier.Render("test", sample)
	if err != nil {
		return maintenanceFailure(err)
	}
	fmt.Println(serverCLIText("cli.server.maintenance.email_sending", map[string]string{"recipient": recipient, "subject": message.Subject}))
	if err := notifier.SendTest(ctx, recipient); err != nil {
		_ = recordEmailTestAudit(ctx, store, false)
		return maintenanceFailure(err)
	}
	if err := recordEmailTestAudit(ctx, store, true); err != nil {
		return serverCLIError("maintenance_email_audit_failed", nil, err)
	}
	return nil
}

func recordEmailTestAudit(ctx context.Context, store *database.Store, success bool) error {
	return store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO audit_log(level,category,action,target_type,target_id,success) VALUES('info','email','email.test','template','test',?)`), success)
		return maintenanceFailure(err)
	})
}

func openAuthorizedMaintenanceDB(configPath, databaseDir string) (*database.Store, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	if err := authorizeMaintenance(cfg.Server.Token, databaseDir, false, "cli.server.maintenance.operator_token_prompt"); err != nil {
		return nil, err
	}
	store, err := database.OpenConfigured(cfg.Server.Database.Driver, cfg.Server.Database.URL, cfg.Server.Database.Token, database.Pool{})
	if err != nil {
		return nil, serverCLIError("maintenance_open_database", nil, err)
	}
	return store, nil
}

func runSchedulerMaintenance(args []string, configPath, databaseDir string) error {
	if len(args) == 0 {
		return serverCLIError("maintenance_usage_scheduler", nil, nil)
	}
	store, err := openAuthorizedMaintenanceDB(configPath, databaseDir)
	if err != nil {
		return maintenanceFailure(err)
	}
	defer func() { closeWithLog("maintenance database", store.Close) }()
	ctx := context.Background()
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return serverCLIError("maintenance_usage_scheduler_list", nil, nil)
		}
		reader, err := store.Read(ctx)
		if err != nil {
			return maintenanceFailure(err)
		}
		rows, err := reader.QueryContext(ctx, store.MapObjectNames(`SELECT id,schedule,enabled,last_run,next_run,last_status,run_count,fail_count FROM scheduler_tasks ORDER BY id`))
		if err != nil {
			return maintenanceFailure(err)
		}
		defer func() { closeWithLog("scheduler task rows", rows.Close) }()
		for rows.Next() {
			var id, schedule string
			var enabled bool
			var lastRun, nextRun sql.NullInt64
			var status sql.NullString
			var runs, failures int64
			if err := rows.Scan(&id, &schedule, &enabled, &lastRun, &nextRun, &status, &runs, &failures); err != nil {
				return maintenanceFailure(err)
			}
			fmt.Println(serverCLIText("cli.server.maintenance.scheduler_list_row", map[string]string{"id": id, "schedule": schedule, "enabled": strconv.FormatBool(enabled), "status": status.String, "last_run": formatUnix(lastRun), "next_run": formatUnix(nextRun), "runs": strconv.FormatInt(runs, 10), "failures": strconv.FormatInt(failures, 10)}))
		}
		return maintenanceFailure(rows.Err())
	case "show":
		if len(args) != 2 {
			return serverCLIError("maintenance_usage_scheduler_show", nil, nil)
		}
		reader, err := store.Read(ctx)
		if err != nil {
			return maintenanceFailure(err)
		}
		var id, schedule string
		var enabled bool
		var lastRun, nextRun sql.NullInt64
		var status, lastError sql.NullString
		var runs, failures int64
		err = reader.QueryRowContext(ctx, store.MapObjectNames(`SELECT id,schedule,enabled,last_run,next_run,last_status,last_error,run_count,fail_count FROM scheduler_tasks WHERE id=?`), args[1]).Scan(&id, &schedule, &enabled, &lastRun, &nextRun, &status, &lastError, &runs, &failures)
		if err != nil {
			return serverCLIError("maintenance_scheduler_task", map[string]string{"task": args[1]}, err)
		}
		fmt.Println(serverCLIText("cli.server.maintenance.scheduler_details", map[string]string{"id": id, "schedule": schedule, "enabled": strconv.FormatBool(enabled), "last_run": formatUnix(lastRun), "next_run": formatUnix(nextRun), "status": status.String, "error": lastError.String, "runs": strconv.FormatInt(runs, 10), "failures": strconv.FormatInt(failures, 10)}))
		return nil
	case "history":
		if len(args) != 2 {
			return serverCLIError("maintenance_usage_scheduler_history", nil, nil)
		}
		reader, err := store.Read(ctx)
		if err != nil {
			return maintenanceFailure(err)
		}
		rows, err := reader.QueryContext(ctx, store.MapObjectNames(`SELECT started_at,finished_at,status,error,duration_ms FROM scheduler_history WHERE task_id=? ORDER BY started_at DESC LIMIT 100`), args[1])
		if err != nil {
			return maintenanceFailure(err)
		}
		defer func() { closeWithLog("scheduler history rows", rows.Close) }()
		for rows.Next() {
			var started int64
			var finished sql.NullInt64
			var status string
			var message sql.NullString
			var duration sql.NullInt64
			if err := rows.Scan(&started, &finished, &status, &message, &duration); err != nil {
				return maintenanceFailure(err)
			}
			fmt.Println(serverCLIText("cli.server.maintenance.scheduler_history_row", map[string]string{"started": time.Unix(started, 0).UTC().Format(time.RFC3339), "finished": formatUnix(finished), "status": status, "duration_ms": strconv.FormatInt(duration.Int64, 10), "error": message.String}))
		}
		return maintenanceFailure(rows.Err())
	case "run", "enable", "disable":
		if len(args) != 2 {
			return serverCLIError("maintenance_usage_scheduler_action", map[string]string{"action": args[0]}, nil)
		}
		id := args[1]
		action := args[0]
		details, _ := json.Marshal(map[string]string{"task_id": id})
		err := store.Write(ctx, func(tx *sql.Tx) error {
			var exists int
			if err := tx.QueryRowContext(ctx, store.MapObjectNames(`SELECT COUNT(*) FROM scheduler_tasks WHERE id=?`), id).Scan(&exists); err != nil {
				return maintenanceFailure(err)
			}
			if exists != 1 {
				return serverCLIError("maintenance_scheduler_task_not_found", map[string]string{"task": id}, nil)
			}
			if _, err := tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO scheduler_commands(task_id,action,created_at) VALUES(?,?,?)`), id, action, time.Now().Unix()); err != nil {
				return maintenanceFailure(err)
			}
			_, err := tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO audit_log(level,category,action,target_type,target_id,details,success) VALUES('info','scheduler',?,'task',?,?,1)`), action, id, string(details))
			return maintenanceFailure(err)
		})
		if err != nil {
			return maintenanceFailure(err)
		}
		fmt.Println(serverCLIText("cli.server.maintenance.scheduler_action_queued", map[string]string{"action": action, "task": id}))
		return nil
	default:
		return serverCLIError("maintenance_unknown_scheduler_action", map[string]string{"action": args[0]}, nil)
	}
}

func runSecurityMaintenance(args []string, configPath, databaseDir string) error {
	if len(args) == 0 {
		return serverCLIError("maintenance_usage_security", nil, nil)
	}
	store, err := openAuthorizedMaintenanceDB(configPath, databaseDir)
	if err != nil {
		return maintenanceFailure(err)
	}
	defer func() { closeWithLog("maintenance database", store.Close) }()
	ctx := context.Background()
	switch args[0] {
	case "list":
		status := ""
		if len(args) == 3 && args[1] == "--status" {
			status = args[2]
		} else if len(args) != 1 {
			return serverCLIError("maintenance_usage_security_list", nil, nil)
		}
		reader, err := store.Read(ctx)
		if err != nil {
			return maintenanceFailure(err)
		}
		query := store.MapObjectNames(`SELECT tracking_id,status,severity,component,created_at,updated_at FROM security_reports`)
		var rows *sql.Rows
		if status != "" {
			rows, err = reader.QueryContext(ctx, query+` WHERE status=? ORDER BY created_at DESC`, status)
		} else {
			rows, err = reader.QueryContext(ctx, query+` ORDER BY created_at DESC`)
		}
		if err != nil {
			return maintenanceFailure(err)
		}
		defer func() { closeWithLog("security report rows", rows.Close) }()
		for rows.Next() {
			var id, state, severity, component string
			var created, updated time.Time
			if err := rows.Scan(&id, &state, &severity, &component, &created, &updated); err != nil {
				return maintenanceFailure(err)
			}
			fmt.Printf("%s\t%s\t%s\t%s\t%s\t%s\n", id, state, severity, component, created.UTC().Format(time.RFC3339), updated.UTC().Format(time.RFC3339))
		}
		return maintenanceFailure(rows.Err())
	case "show":
		if len(args) != 2 {
			return serverCLIError("maintenance_usage_security_show", nil, nil)
		}
		reader, err := store.Read(ctx)
		if err != nil {
			return maintenanceFailure(err)
		}
		var id, state, severity, component, comment string
		var disclosure sql.NullString
		var created, updated time.Time
		err = reader.QueryRowContext(ctx, store.MapObjectNames(`SELECT tracking_id,status,severity,component,researcher_comment,disclosure_date,created_at,updated_at FROM security_reports WHERE tracking_id=?`), args[1]).Scan(&id, &state, &severity, &component, &comment, &disclosure, &created, &updated)
		if err != nil {
			return serverCLIError("maintenance_security_report", map[string]string{"tracking_id": args[1]}, err)
		}
		fmt.Println(serverCLIText("cli.server.maintenance.security_report_details", map[string]string{"tracking_id": id, "status": state, "severity": severity, "component": component, "created_at": created.UTC().Format(time.RFC3339), "updated_at": updated.UTC().Format(time.RFC3339), "disclosure_date": disclosure.String, "comment": comment}))
		return nil
	case "update":
		if len(args) < 2 {
			return serverCLIError("maintenance_usage_security_update", nil, nil)
		}
		id := args[1]
		values := map[string]string{}
		for i := 2; i < len(args); i++ {
			if i+1 >= len(args) {
				return serverCLIError("maintenance_security_option_value_missing", map[string]string{"option": args[i]}, nil)
			}
			key := strings.TrimPrefix(args[i], "--")
			if key != "status" && key != "comment" && key != "disclosure-date" && key != "severity" {
				return serverCLIError("maintenance_security_option_unknown", map[string]string{"option": args[i]}, nil)
			}
			values[key] = args[i+1]
			i++
		}
		if len(values) == 0 {
			return serverCLIError("maintenance_security_update_field_required", nil, nil)
		}
		oldStatus := ""
		if values["status"] != "" {
			reader, err := store.Read(ctx)
			if err != nil {
				return maintenanceFailure(err)
			}
			if err := reader.QueryRowContext(ctx, store.MapObjectNames(`SELECT status FROM security_reports WHERE tracking_id=?`), id).Scan(&oldStatus); err != nil {
				return serverCLIError("maintenance_security_report", map[string]string{"tracking_id": id}, err)
			}
		}
		if err := updateSecurityReport(store, id, values); err != nil {
			return err
		}
		if status := values["status"]; status != "" && status != oldStatus {
			return notifySecurityReportStatus(configPath, store, id, status)
		}
		return nil
	default:
		return serverCLIError("maintenance_security_action_unknown", map[string]string{"action": args[0]}, nil)
	}
}

func notifySecurityReportStatus(configPath string, store *database.Store, trackingID, status string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return maintenanceFailure(err)
	}
	mail := cfg.Server.Notifications.Email
	if strings.TrimSpace(mail.SMTP.Host) == "" || strings.TrimSpace(mail.From.Email) == "" {
		return nil
	}
	recipient, err := contact.SecurityReportRecipient(context.Background(), store, trackingID, cfg.Server.EncryptionKey)
	if err != nil {
		return maintenanceFailure(err)
	}
	if recipient == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	notifier, err := notifications.Start(ctx, notifications.Config{
		SMTP:     notifications.SMTPConfig{Host: mail.SMTP.Host, Port: mail.SMTP.Port, Username: mail.SMTP.Username, Password: mail.SMTP.Password, TLS: mail.SMTP.TLS},
		FromName: mail.From.Name, FromEmail: mail.From.Email, ReplyTo: mail.ReplyTo,
		AppName: "Quotes", AppURL: cfg.Server.BaseURL, FQDN: cfg.Server.FQDN,
		ConfigDir: filepath.Dir(configPath), Language: cfg.Server.I18N.DefaultLanguage,
	}, nil)
	if err != nil {
		return maintenanceFailure(err)
	}
	defer func() { closeWithLog("notification service", notifier.Close) }()
	if !notifier.Status().Enabled {
		return nil
	}
	return maintenanceFailure(notifier.SendTemplate(ctx, "security_report_status", recipient, map[string]string{
		"tracking_id": trackingID,
		"status":      status,
	}))
}

func updateSecurityReport(store *database.Store, id string, values map[string]string) error {
	ctx := context.Background()
	allowedStatus := map[string]int{"received": 0, "triaged": 1, "confirmed": 2, "patching": 3, "disclosed": 4, "wont_fix": 4}
	if value := values["status"]; value != "" {
		if _, ok := allowedStatus[value]; !ok {
			return serverCLIError("maintenance_security_status_invalid", map[string]string{"status": value}, nil)
		}
	}
	if value := values["severity"]; value != "" {
		if value != "critical" && value != "high" && value != "medium" && value != "low" && value != "informational" {
			return serverCLIError("maintenance_security_severity_invalid", map[string]string{"severity": value}, nil)
		}
	}
	if value := values["disclosure-date"]; value != "" {
		if _, err := time.Parse("2006-01-02", value); err != nil {
			return serverCLIError("maintenance_security_disclosure_date_invalid", nil, nil)
		}
	}
	return store.Write(ctx, func(tx *sql.Tx) error {
		var oldStatus, creditPref string
		var severity, creditName string
		if err := tx.QueryRowContext(ctx, store.MapObjectNames(`SELECT status,severity,credit_pref,COALESCE(credit_name,'') FROM security_reports WHERE tracking_id=?`), id).Scan(&oldStatus, &severity, &creditPref, &creditName); err != nil {
			return serverCLIError("maintenance_security_report", map[string]string{"tracking_id": id}, err)
		}
		if next := values["status"]; next != "" && next != oldStatus {
			if allowedStatus[next] < allowedStatus[oldStatus] || oldStatus == "disclosed" || oldStatus == "wont_fix" {
				return serverCLIError("maintenance_security_transition_invalid", nil, nil)
			}
		}
		if next := values["severity"]; next != "" {
			severity = next
		}
		status := oldStatus
		if values["status"] != "" {
			status = values["status"]
		}
		comment := values["comment"]
		if len(comment) > 2000 {
			return serverCLIError("maintenance_security_comment_too_long", nil, nil)
		}
		var disclosure interface{}
		if value, ok := values["disclosure-date"]; ok {
			if value == "" {
				disclosure = nil
			} else {
				disclosure = value
			}
		}
		_, err := tx.ExecContext(ctx, store.MapObjectNames(`UPDATE security_reports SET status=?,severity=?,researcher_comment=CASE WHEN ? THEN ? ELSE researcher_comment END,disclosure_date=CASE WHEN ? THEN ? ELSE disclosure_date END,updated_at=CURRENT_TIMESTAMP,closed_at=CASE WHEN ? IN ('disclosed','wont_fix') THEN COALESCE(closed_at,CURRENT_TIMESTAMP) ELSE closed_at END WHERE tracking_id=?`), status, severity, valuesHas(values, "comment"), comment, valuesHas(values, "disclosure-date"), disclosure, status, id)
		if err != nil {
			return maintenanceFailure(err)
		}
		if status == "disclosed" && oldStatus != "disclosed" && creditPref != "no" {
			credit := creditName
			if creditPref == "anon" {
				var count int
				if err := tx.QueryRowContext(ctx, store.MapObjectNames(`SELECT COUNT(*) FROM security_thanks WHERE credit LIKE 'Anonymous Researcher #%'`)).Scan(&count); err != nil {
					return maintenanceFailure(err)
				}
				credit = serverCLIText("cli.server.security.anonymous_researcher", map[string]string{"number": strconv.Itoa(count + 1)})
			}
			if credit != "" {
				_, err = tx.ExecContext(ctx, store.MapObjectNames(`INSERT OR IGNORE INTO security_thanks(tracking_id,credit,severity,disclosed_on) VALUES(?,?,?,?)`), id, credit, severity, time.Now().UTC().Format("2006-01-02"))
				if err != nil {
					return maintenanceFailure(err)
				}
			}
		}
		details, _ := json.Marshal(map[string]interface{}{"old_status": oldStatus, "new_status": status, "severity": values["severity"], "disclosure_date_changed": valuesHas(values, "disclosure-date"), "comment_changed": valuesHas(values, "comment")})
		_, err = tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO audit_log(level,category,action,target_type,target_id,details,success) VALUES('info','security','security.report_updated','security_report',?,?,1)`), id, string(details))
		return maintenanceFailure(err)
	})
}

func valuesHas(values map[string]string, key string) bool { _, ok := values[key]; return ok }
func formatUnix(value sql.NullInt64) string {
	if !value.Valid {
		return ""
	}
	return time.Unix(value.Int64, 0).UTC().Format(time.RFC3339)
}

func complianceEnabled(compliance config.ComplianceConfig) bool {
	return compliance.GDPR || compliance.CCPA || compliance.HIPAA || compliance.SOC2 || compliance.PCIDSS || compliance.ISO27001 || compliance.FedRAMP || compliance.LGPD || compliance.PIPEDA || compliance.APPI || compliance.PDPA
}

func readBackupPassword() (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", serverCLIError("maintenance_backup_password_terminal_required", nil, nil)
	}
	fmt.Fprint(os.Stderr, serverCLIText("cli.server.maintenance.backup_password_prompt", nil))
	value, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", serverCLIError("maintenance_read_backup_password", nil, err)
	}
	return string(value), nil
}

func runUpdateMaintenance(args []string, configPath string) error {
	if len(args) == 0 {
		args = []string{"yes"}
	}
	if args[0] == "branch" {
		if len(args) != 2 {
			return serverCLIError("maintenance_usage_update_branch", nil, nil)
		}
		dirs := paths.GetDirectories()
		cfg, err := config.Load(configPath)
		if err != nil {
			return maintenanceFailure(err)
		}
		if err := authorizeMaintenance(cfg.Server.Token, dirs.Database, false, "cli.server.maintenance.operator_token_prompt"); err != nil {
			return maintenanceFailure(err)
		}
		return config.SetUpdateBranch(configPath, args[1])
	}
	if len(args) != 1 || (args[0] != "check" && args[0] != "yes") {
		return serverCLIError("maintenance_usage_update", nil, nil)
	}
	dirs := paths.GetDirectories()
	if configPath == "" {
		configPath = filepath.Join(dirs.Config, "server.yml")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return maintenanceFailure(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	release, err := service.CheckForUpdate(ctx, Version, cfg.Server.Update.Branch, buildEpoch())
	if err != nil {
		return serverCLIError("maintenance_check_updates", nil, err)
	}
	if release == nil {
		fmt.Println(serverCLIText("cli.server.maintenance.update_up_to_date", map[string]string{"version": Version, "channel": cfg.Server.Update.Branch}))
		return nil
	}
	if args[0] == "check" {
		fmt.Println(serverCLIText("cli.server.maintenance.update_available", map[string]string{"version": release.TagName, "published": release.PublishedAt.UTC().Format(time.RFC3339)}))
		return nil
	}
	if !service.CanReplaceExecutable() {
		return serverCLIError("maintenance_update_write_access_required", nil, nil)
	}
	if err := service.InstallUpdate(ctx, release); err != nil {
		return serverCLIError("maintenance_install_update", map[string]string{"version": release.TagName}, err)
	}
	installed, state, _, _ := service.Status()
	if installed == "installed" && state == "running" {
		if service.RequiresElevation("restart") {
			if !service.CanEscalate() {
				return serverCLIError("maintenance_update_restart_privileges", nil, nil)
			}
			fmt.Fprintln(os.Stderr, serverCLIText("cli.server.maintenance.update_restart_prompt", nil))
			if !confirmYes() {
				return serverCLIError("maintenance_update_restart_declined", nil, nil)
			}
			return service.ExecElevated([]string{os.Args[0], "--service", "restart"})
		}
		if err := service.Restart(); err != nil {
			return serverCLIError("maintenance_update_restart_failed", nil, err)
		}
	}
	fmt.Println(serverCLIText("cli.server.maintenance.update_installed", map[string]string{"version": release.TagName}))
	return nil
}

func authorizeMaintenance(operatorToken, databaseDir string, allowEmpty bool, promptKey string) error {
	if service.IsElevated() {
		return nil
	}
	current, err := user.Current()
	if err != nil {
		return serverCLIError("maintenance_identify_user", nil, err)
	}
	if allowEmpty {
		empty, err := databaseIsEmpty(filepath.Join(databaseDir, "server.db"))
		if err != nil {
			return serverCLIError("maintenance_inspect_database", nil, err)
		}
		if empty {
			return nil
		}
	}
	if current.Username != "quotes" {
		return serverCLIError("maintenance_operator_authorization_required", nil, nil)
	}
	if operatorToken == "" {
		return serverCLIError("maintenance_operator_token_unconfigured", nil, nil)
	}
	fmt.Fprint(os.Stderr, serverCLIText(promptKey, nil))
	provided, err := readMaintenanceSecret()
	if err != nil {
		return maintenanceFailure(err)
	}
	if len(provided) != len(operatorToken) || subtle.ConstantTimeCompare([]byte(provided), []byte(operatorToken)) != 1 {
		return serverCLIError("maintenance_operator_token_invalid", nil, nil)
	}
	return nil
}

func maintenanceFailure(err error) error {
	if err == nil {
		return nil
	}
	return serverCLIError("maintenance_operation_failed", nil, err)
}

func databaseIsEmpty(databasePath string) (bool, error) {
	if _, err := os.Stat(databasePath); os.IsNotExist(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	store, err := database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		return false, err
	}
	defer func() { closeWithLog("maintenance database", store.Close) }()
	reader, err := store.Read(context.Background())
	if err != nil {
		return false, err
	}
	var count int
	if err := reader.QueryRow(store.MapObjectNames("SELECT COUNT(*) FROM owners")).Scan(&count); err != nil {
		return false, err
	}
	return count == 0, nil
}

func readMaintenanceSecret() (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", serverCLIError("maintenance_operator_token_terminal_required", nil, nil)
	}
	value, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", serverCLIError("maintenance_read_operator_token", nil, err)
	}
	return strings.TrimSpace(string(value)), nil
}
