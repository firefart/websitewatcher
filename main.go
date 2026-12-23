package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/firefart/websitewatcher/internal/config"
	"github.com/firefart/websitewatcher/internal/database"
	"github.com/firefart/websitewatcher/internal/diff"
	"github.com/firefart/websitewatcher/internal/dns"
	"github.com/firefart/websitewatcher/internal/http"
	"github.com/firefart/websitewatcher/internal/mail"
	"github.com/firefart/websitewatcher/internal/taskmanager"
	"github.com/firefart/websitewatcher/internal/watch"
	"github.com/firefart/websitewatcher/internal/webhook"
	"github.com/goforj/godump"
	"github.com/google/uuid"
	"github.com/hashicorp/go-multierror"
)

type app struct {
	logger       *slog.Logger
	config       config.Configuration
	dryRun       bool
	dumpDiffHTML bool
	db           database.Interface
	taskmanager  *taskmanager.TaskManager
	errorOccured atomic.Bool // only used in once mode to track if we should exit with an error code; atomic because cron jobs run concurrently
	timezone     *time.Location
}

const (
	runModeCron = "cron"
	runModeOnce = "once"
)

func main() {
	var debugMode bool
	var configFilename string
	var jsonOutput bool
	var dryRun bool
	var dumpDiffHTML bool
	var version bool
	var configCheckMode bool
	var runMode string
	flag.BoolVar(&debugMode, "debug", false, "Enable DEBUG mode")
	flag.StringVar(&configFilename, "config", "", "config file to use")
	flag.BoolVar(&jsonOutput, "json", false, "output in json instead")
	flag.BoolVar(&dryRun, "dry-run", false, "dry-run - send no emails")
	flag.BoolVar(&dumpDiffHTML, "dump-diff-html", false, "dump the html diff to a file")
	flag.BoolVar(&configCheckMode, "configcheck", false, "just check the config")
	flag.BoolVar(&version, "version", false, "show version")
	flag.StringVar(&runMode, "mode", runModeCron, "runmode: cron or once")
	flag.Parse()

	if version {
		buildInfo, ok := debug.ReadBuildInfo()
		if !ok {
			fmt.Println("Unable to determine version information") // nolint:forbidigo
			os.Exit(1)
		}
		fmt.Printf("%s", buildInfo) // nolint:forbidigo
		os.Exit(0)
	}

	logger := newLogger(debugMode, jsonOutput)
	app := app{
		logger: logger,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, os.Kill)
	defer cancel()

	var err error
	if configCheckMode {
		err = configCheck(configFilename)
	} else {
		err = app.run(ctx, dryRun, dumpDiffHTML, configFilename, runMode)
	}
	if err != nil {
		// check if we have a multierror
		if merr, ok := errors.AsType[*multierror.Error](err); ok {
			for _, e := range merr.Errors {
				app.logError(e)
			}
			os.Exit(1) // nolint: gocritic
		}
		// a normal error
		app.logError(err)
		os.Exit(1) // nolint: gocritic
	}

	// ensure we exit with an error code if an error occurred in once mode
	if runMode == runModeOnce && app.errorOccured.Load() {
		os.Exit(1) // nolint: gocritic
	}
}

func (app *app) logError(err error) {
	app.errorOccured.Store(true)
	app.logger.Error("error occurred", slog.String("err", err.Error()))
}

func configCheck(configFilename string) error {
	_, err := config.GetConfig(configFilename)
	return err
}

func (app *app) run(ctx context.Context, dryRun, dumpDiffHTML bool, configFile string, runMode string) error {
	if runMode != runModeCron && runMode != runModeOnce {
		return fmt.Errorf("invalid runmode %q, must be either cron or once", runMode)
	}

	if configFile == "" {
		return errors.New("please supply a config file")
	}

	configuration, err := config.GetConfig(configFile)
	if err != nil {
		return err
	}

	app.logger.Debug(fmt.Sprintf("config: %s", godump.DumpStr(configuration)))

	db, err := database.New(ctx, configuration, app.logger)
	if err != nil {
		return err
	}

	defer func() {
		if err := db.Close(configuration.GracefulTimeout); err != nil {
			app.logger.Error("error on database close", slog.String("err", err.Error()))
		}
	}()

	app.config = configuration
	app.dryRun = dryRun
	app.dumpDiffHTML = dumpDiffHTML
	app.db = db

	if configuration.Location != "" {
		tz, err := time.LoadLocation(configuration.Location)
		if err != nil {
			return fmt.Errorf("could not load timezone %q: %w", configuration.Location, err)
		}
		app.timezone = tz
	} else {
		app.timezone = time.UTC
	}

	app.taskmanager, err = taskmanager.New(app.logger)
	if err != nil {
		return fmt.Errorf("could not create taskmanager: %w", err)
	}

	// remove old websites in the database on each run
	newEntries, deletedRows, err := db.PrepareDatabase(ctx, configuration)
	if err != nil {
		return fmt.Errorf("[CLEANUP] %w", err)
	}
	if deletedRows > 0 {
		app.logger.Info("removed old entries from database", slog.Int("deleted-rows", deletedRows))
	}

	firstRunners := make(map[uuid.UUID]string)
	for _, wc := range configuration.Watches {
		if wc.Disabled {
			app.logger.Info("skipping watch because it's disabled", slog.String("name", wc.Name))
			continue
		}

		w, err := app.newWatch(wc)
		if err != nil {
			return fmt.Errorf("could not create watch %q: %w", wc.Name, err)
		}

		job := func() {
			if err := app.processWatch(ctx, w); err != nil {
				app.logError(fmt.Errorf("[%s] error: %w", w.Name, err))
				if !app.dryRun {
					mailer, mailErr := mail.New(configuration, app.logger)
					if mailErr != nil {
						app.logError(fmt.Errorf("[%s] error: %w", w.Name, mailErr))
						return
					}
					if err2 := mailer.SendErrorEmail(ctx, w, err); err2 != nil {
						app.logError(err2)
						return
					}
				}
				return
			}
		}
		switch runMode {
		case runModeOnce:
			// check the context in once mode to bail out on error or ctrl+c
			select {
			case <-ctx.Done():
				app.errorOccured.Store(true)
				return errors.New("execution cancelled before all jobs were run")
			default:
			}
			app.logger.Info("running watch immediately", slog.String("name", w.Name))
			job()
		case runModeCron:
			entryID, err := app.taskmanager.AddTask(w.Name, w.Cron, job)
			if err != nil {
				app.logError(err)
				continue
			}
			app.logger.Debug("added task", slog.String("id", entryID.String()), slog.String("name", w.Name), slog.String("schedule", w.Cron))

			// determine if it's a new job that has never been run
			for _, tmp := range newEntries {
				if tmp.Name == wc.Name && tmp.URL == wc.URL {
					firstRunners[entryID] = wc.Name
					break
				}
			}
		default:
			return fmt.Errorf("invalid runmode %q, must be either cron or once", runMode)
		}
	}

	// taskmanager is only used in cron mode
	if runMode == runModeCron {
		// all tasks added, start the cron
		app.taskmanager.Start()
		// if it's a new job run it manually to add a baseline to the database
		// also run as a go func so the program does not block
		for entryID, entryName := range firstRunners {
			go func(id uuid.UUID, name string) {
				app.logger.Debug("running new job", slog.String("name", name))
				if err := app.taskmanager.RunJob(id); err != nil {
					app.logError(err)
					return
				}
			}(entryID, entryName)
		}

		// wait for ctrl+c, only in cron mode
		<-ctx.Done()

		if err := app.taskmanager.Stop(); err != nil {
			return fmt.Errorf("error stopping taskmanager: %w", err)
		}
	}

	return nil
}

func (app *app) newWatch(wc config.WatchConfig) (watch.Watch, error) {
	if wc.Type == config.WatchTypeDNS {
		dnsClient, err := dns.NewClient(wc.DNS.Server, app.config.Timeout)
		if err != nil {
			return watch.Watch{}, fmt.Errorf("could not create dns client: %w", err)
		}
		return watch.NewDNS(wc, app.logger, dnsClient)
	}

	httpClient, err := http.NewHTTPClient(app.logger, app.config.Useragent, app.config.Timeout, app.config.Proxy, wc.InsecureSkipVerify)
	if err != nil {
		return watch.Watch{}, fmt.Errorf("could not create http client: %w", err)
	}
	return watch.New(wc, app.logger, httpClient), nil
}

func (app *app) processWatch(ctx context.Context, w watch.Watch) error {
	watchReturn, err := w.Process(ctx, app.config)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Timeout() {
			// ignore timeout errors so outer mail will not send emails on, them
			// we also do not update the database, so we keep the old, non timeout
			// content in there
			app.logger.Info("watch timed out, ignoring", slog.String("name", w.Name))
			return nil
		}
		if invalidErr, ok := errors.AsType[*watch.InvalidResponseError](err); ok {
			// we still have an error or soft error after all retries
			app.logger.Error("invalid response", slog.String("name", w.Name), slog.String("error-message", invalidErr.ErrorMessage), slog.Int("error-code", invalidErr.StatusCode), slog.String("error-body", string(invalidErr.Body)), slog.Duration("duration", invalidErr.Duration))

			// do not send error emails on these status codes
			ignoreStatusCode := false
			for _, ignore := range app.config.NoErrorMailOnStatusCode {
				if invalidErr.StatusCode == ignore {
					ignoreStatusCode = true
				}
			}
			// if we hit an error that we should ignore, bail out
			for _, ignore := range w.NoErrorMailOnStatusCode {
				if invalidErr.StatusCode == ignore {
					ignoreStatusCode = true
				}
			}
			// if statuscode is ignored, do not send email
			if ignoreStatusCode {
				app.logger.Info("not sending error mail because status is excluded", slog.String("name", w.Name), slog.Int("status-code", invalidErr.StatusCode))
				return nil
			}

			// send mail to indicate we might have an error
			if !app.dryRun {
				app.logger.Info("sending watch error email", slog.String("name", w.Name))
				mailer, err := mail.New(app.config, app.logger)
				if err != nil {
					return fmt.Errorf("could not create mailer: %w", err)
				}
				if err := mailer.SendWatchError(ctx, w, invalidErr); err != nil {
					return fmt.Errorf("could not send error email: %w", err)
				}
			}
			return nil
		}
		return fmt.Errorf("could not process watch: %w", err)
	}

	watchID, lastFetch, lastContent, err := app.db.GetLastContent(ctx, w.Name, w.URL)
	if err != nil {
		// if it's a new website not yet in the database only process new entries and ignore old ones
		if errors.Is(err, database.ErrNotFound) {
			// lastContent = nil on new sites not yet processed, so send no email here
			app.logger.Info("new website detected, not comparing", slog.String("name", w.Name))
			app.logger.Debug("website content", slog.String("content", string(watchReturn.Body)))
			if _, err2 := app.db.InsertWatch(ctx, w.Name, w.URL, watchReturn.Body); err2 != nil {
				return fmt.Errorf("could not insert new watch: %w", err2)
			}
			return nil
		}
		// other error, just return it
		return fmt.Errorf("could not get last content: %w", err)
	}

	if !bytes.Equal(lastContent, watchReturn.Body) {
		m := diff.Metadata{
			Name:            w.Name,
			URL:             w.URL,
			Description:     w.Description,
			JQ:              w.JQ,
			RequestDuration: watchReturn.Duration.Round(time.Millisecond),
			StatusCode:      watchReturn.StatusCode,
			BodyLength:      len(watchReturn.Body),
			LastFetch:       lastFetch.In(app.timezone),
		}
		d, err := diff.GenerateDiff(ctx, string(lastContent), string(watchReturn.Body))
		if err != nil {
			return fmt.Errorf("could not create diff: %w", err)
		}

		if app.dumpDiffHTML {
			// dump the diff to a file
			dumpFile := fmt.Sprintf("dump_%s_%s.html", time.Now().Format("20060102150405"), w.Name)
			h, err := d.HTML(ctx, &m)
			if err != nil {
				return fmt.Errorf("could not create html diff: %w", err)
			}
			if err := os.WriteFile(dumpFile, []byte(h), 0o600); err != nil {
				return fmt.Errorf("could not write diff file: %w", err)
			}
			app.logger.Info("dumped html diff to file", slog.String("file", dumpFile))
		}

		var webhookErr error
		if app.dryRun {
			app.logger.Info("Dry Run: Website differs", slog.String("name", w.Name), slog.String("last-content", string(lastContent)), slog.String("returned-body", string(watchReturn.Body)))
		} else {
			app.logger.Info("sending diff email", slog.String("name", w.Name))
			mailer, err := mail.New(app.config, app.logger)
			if err != nil {
				return fmt.Errorf("could not create mailer: %w", err)
			}
			subject := fmt.Sprintf("[%s] change detected", w.Name)
			if err := mailer.SendDiffEmail(ctx, subject, d, &m, w.AdditionalTo); err != nil {
				// mail is the primary notification channel: do not update the database on failure so
				// the change is picked up and retried again on the next run
				return fmt.Errorf("error on sending email: %w", err)
			}
			// the diff email already went out, so a failing webhook must not block the
			// database update below - otherwise the same content change would be detected
			// (and the already delivered email resent) on every subsequent run until the
			// webhook succeeds. Webhook errors are still collected and reported.
			webhookErr = app.sendWebhooks(ctx, w, d, &m)
		}

		// update database entry now that the change has been (attempted to be) reported
		if err := app.db.UpdateLastContent(ctx, watchID, watchReturn.Body); err != nil {
			return fmt.Errorf("could not update last content: %w", err)
		}

		if webhookErr != nil {
			return fmt.Errorf("could not send webhooks: %w", webhookErr)
		}

		return nil
	}

	app.logger.Info("no change detected", slog.String("name", w.Name))

	if err := app.db.UpdateLastContent(ctx, watchID, watchReturn.Body); err != nil {
		return fmt.Errorf("could not update last content: %w", err)
	}

	return nil
}

// sendWebhooks sends the diff to all configured webhooks for a watch. All webhooks are attempted
// even if one fails, and the errors are combined into a single returned error.
func (app *app) sendWebhooks(ctx context.Context, w watch.Watch, d *diff.Diff, m *diff.Metadata) error {
	var result error
	for _, wh := range w.Webhooks {
		app.logger.Info("sending webhook", slog.String("name", w.Name), slog.String("url", wh.URL))
		httpClient, err := http.NewHTTPClient(app.logger, app.config.Useragent, app.config.Timeout, app.config.Proxy, w.InsecureSkipVerify)
		if err != nil {
			result = multierror.Append(result, fmt.Errorf("could not create http client for webhook %s: %w", wh.URL, err))
			continue
		}
		if err := webhook.Send(ctx, app.logger, httpClient, wh, d, m); err != nil {
			result = multierror.Append(result, fmt.Errorf("could not send webhook %s: %w", wh.URL, err))
		}
	}
	return result
}
