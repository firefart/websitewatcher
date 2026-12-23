package config

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/firefart/websitewatcher/internal/dns"
	"github.com/firefart/websitewatcher/internal/helper"
	"github.com/hashicorp/go-multierror"
	"github.com/knadh/koanf/parsers/json"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/structs"
	"github.com/knadh/koanf/v2"

	"github.com/go-playground/validator/v10"
	"github.com/itchyny/gojq"
)

const DefaultUseragent = "websitewatcher / https://github.com/firefart/websitewatcher"

const (
	WatchTypeHTTP = "http"
	WatchTypeDNS  = "dns"
)

type Configuration struct {
	Mail                    MailConfig       `koanf:"mail"`
	Proxy                   *ProxyConfig     `koanf:"proxy"`
	Retry                   RetryConfig      `koanf:"retry"`
	Useragent               string           `koanf:"useragent"`
	Timeout                 time.Duration    `koanf:"timeout"`
	Database                string           `koanf:"database" validate:"required"`
	NoErrorMailOnStatusCode []int            `koanf:"no_errormail_on_statuscode" validate:"dive,gte=100,lte=999"`
	RetryOnMatch            []string         `koanf:"retry_on_match"`
	CompiledRetryOnMatch    []*regexp.Regexp `koanf:"-"`
	Watches                 []WatchConfig    `koanf:"watches" validate:"dive"`
	GracefulTimeout         time.Duration    `koanf:"graceful_timeout"`
	Location                string           `koanf:"location" validate:"omitempty,timezone"`
}

type ProxyConfig struct {
	URL      string `koanf:"url" validate:"omitempty,url"`
	Username string `koanf:"username" validate:"required_with=Password"`
	Password string `koanf:"password" validate:"required_with=Username"` // nolint:gosec
	NoProxy  string `koanf:"no_proxy"`
}

type MailConfig struct {
	Server   string         `koanf:"server" validate:"required"`
	Port     int            `koanf:"port" validate:"required,gt=0,lte=65535"`
	From     MailConfigFrom `koanf:"from"`
	To       []string       `koanf:"to" validate:"required,dive,email"`
	User     string         `koanf:"user"`
	Password string         `koanf:"password"` // nolint: gosec
	TLS      bool           `koanf:"tls"`
	StartTLS bool           `koanf:"starttls"`
	SkipTLS  bool           `koanf:"skiptls"`
	Retries  int            `koanf:"retries" validate:"required"`
	Timeout  time.Duration  `koanf:"timeout"`
}

type MailConfigFrom struct {
	Name string `koanf:"name" validate:"required"`
	Mail string `koanf:"mail" validate:"required,email"`
}

type RetryConfig struct {
	Count int           `koanf:"count" validate:"gte=1"`
	Delay time.Duration `koanf:"delay" validate:"required"`
}

type WatchConfig struct {
	Type                    string            `koanf:"type" validate:"required,oneof=http dns"`
	DNS                     *DNSConfig        `koanf:"dns"`
	Cron                    string            `koanf:"cron" validate:"required,cron"`
	Name                    string            `koanf:"name" validate:"required"`
	Description             string            `koanf:"description"`
	URL                     string            `koanf:"url" validate:"required,url"`
	Method                  string            `koanf:"method" validate:"required,uppercase"`
	Body                    string            `koanf:"body"`
	Header                  map[string]string `koanf:"header"`
	AdditionalTo            []string          `koanf:"additional_to" validate:"dive,email"`
	NoErrorMailOnStatusCode []int             `koanf:"no_errormail_on_statuscode" validate:"dive,gte=100,lte=999"`
	Disabled                bool              `koanf:"disabled"`
	Pattern                 string            `koanf:"pattern"`
	Replaces                []ReplaceConfig   `koanf:"replaces" validate:"dive"`
	RetryOnMatch            []string          `koanf:"retry_on_match"`
	SkipSofterrorPatterns   bool              `koanf:"skip_soft_error_patterns"`
	JQ                      string            `koanf:"jq"`
	ExtractBody             bool              `koanf:"extract_body"`
	HTML2Text               bool              `koanf:"html2text"`
	Useragent               string            `koanf:"useragent"`
	RemoveEmptyLines        bool              `koanf:"remove_empty_lines"`
	TrimWhitespace          bool              `koanf:"trim_whitespace"`
	ParseRSS                bool              `koanf:"parse_rss"`
	Webhooks                []WebhookConfig   `koanf:"webhooks" validate:"dive"`
	InsecureSkipVerify      bool              `koanf:"insecure_skip_verify"`
}

// DNSConfig contains the options for watches of type dns
type DNSConfig struct {
	Host        string   `koanf:"host" validate:"required"`
	RecordTypes []string `koanf:"record_types" validate:"required"`
	Server      string   `koanf:"server"`
}

type WebhookConfig struct {
	URL       string            `koanf:"url" validate:"required,url"`
	Header    map[string]string `koanf:"header"`
	Method    string            `koanf:"method" validate:"required,uppercase,oneof=GET POST PUT PATCH DELETE"`
	Useragent string            `koanf:"useragent"`
}

type ReplaceConfig struct {
	Pattern     string `koanf:"pattern" validate:"required"`
	ReplaceWith string `koanf:"replace_with"`
}

var defaultConfig = Configuration{
	Retry: RetryConfig{
		Count: 3,
		Delay: 3 * time.Second,
	},
	Database: "db.sqlite3",
	Mail: MailConfig{
		Retries: 3,
		Timeout: 10 * time.Second,
	},
	GracefulTimeout: 5 * time.Second,
	Useragent:       DefaultUseragent,
}

func GetConfig(f string) (Configuration, error) {
	validate := validator.New(validator.WithRequiredStructEnabled())

	k := koanf.NewWithConf(koanf.Conf{
		Delim: ".",
	})

	if err := k.Load(structs.Provider(defaultConfig, "koanf"), nil); err != nil {
		return Configuration{}, fmt.Errorf("could ont load default config: %w", err)
	}

	if err := k.Load(file.Provider(f), json.Parser()); err != nil {
		return Configuration{}, fmt.Errorf("could not load config: %w", err)
	}

	var config Configuration
	if err := k.Unmarshal("", &config); err != nil {
		return Configuration{}, err
	}

	// set some defaults for watches if not set in json
	for i, watch := range config.Watches {
		if watch.Type == "" {
			config.Watches[i].Type = WatchTypeHTTP
		}
		// needs to run before the defaults are set to detect options that are not valid for the type
		if err := prepareDNSWatch(&config.Watches[i]); err != nil {
			return Configuration{}, fmt.Errorf("invalid config for watch %q: %w", watch.Name, err)
		}
		if watch.Method == "" {
			config.Watches[i].Method = http.MethodGet
		}
		// default to hourly checks
		if watch.Cron == "" {
			config.Watches[i].Cron = "@hourly"
		}
	}

	if err := validate.Struct(config); err != nil {
		if _, ok := errors.AsType[*validator.InvalidValidationError](err); ok {
			return Configuration{}, err
		}

		valErr, ok := errors.AsType[validator.ValidationErrors](err)
		if !ok {
			return Configuration{}, fmt.Errorf("could not cast err to ValidationErrors: %w", err)
		}
		var resultErr error
		for _, err := range valErr {
			resultErr = multierror.Append(resultErr, err)
		}
		return Configuration{}, resultErr
	}

	if !helper.IsGitInstalled() {
		return Configuration{}, errors.New("diff mode git requires git to be installed")
	}

	// check for uniqueness
	var tmpArray []string
	for _, wc := range config.Watches {
		key := fmt.Sprintf("%s%s", wc.Name, wc.URL)
		if slices.Contains(tmpArray, key) {
			return Configuration{}, fmt.Errorf("name and url combinations need to be unique. Please use another name or url for entry %s", wc.Name)
		}
		tmpArray = append(tmpArray, key)
	}

	// check for valid jq filters
	for _, wc := range config.Watches {
		if wc.ExtractBody && wc.Pattern != "" {
			return Configuration{}, errors.New("pattern and extractbody can't be used together")
		}

		if (wc.ParseRSS && wc.JQ != "") || (wc.ParseRSS && wc.HTML2Text) || (wc.JQ != "" && wc.HTML2Text) {
			return Configuration{}, errors.New("parse_rss, jq filter and html2text cannot be used at the same time")
		}

		if wc.JQ != "" && wc.ExtractBody {
			return Configuration{}, errors.New("jq filter and extract body cannot be used at the same time")
		}
		if wc.JQ != "" {
			_, err := gojq.Parse(wc.JQ)
			if err != nil {
				return Configuration{}, fmt.Errorf("invalid jq filter %s: %w", wc.JQ, err)
			}
		}

		for _, rc := range wc.Replaces {
			if _, err := regexp.Compile(rc.Pattern); err != nil {
				return Configuration{}, fmt.Errorf("invalid replace pattern %q for watch %q: %w", rc.Pattern, wc.Name, err)
			}
		}

		for _, p := range wc.RetryOnMatch {
			if _, err := regexp.Compile(p); err != nil {
				return Configuration{}, fmt.Errorf("invalid retry_on_match pattern %q for watch %q: %w", p, wc.Name, err)
			}
		}
	}

	for _, p := range config.RetryOnMatch {
		re, err := regexp.Compile(p)
		if err != nil {
			return Configuration{}, fmt.Errorf("invalid global retry_on_match pattern %q: %w", p, err)
		}
		config.CompiledRetryOnMatch = append(config.CompiledRetryOnMatch, re)
	}

	return config, nil
}

// prepareDNSWatch validates and normalizes the dns options. It also sets the URL of dns watches, as
// watches are identified by name and url in the database.
func prepareDNSWatch(wc *WatchConfig) error {
	if wc.Type != WatchTypeDNS {
		if wc.DNS != nil {
			return errors.New("the dns option can only be used with type dns")
		}
		return nil
	}

	if wc.DNS == nil {
		return errors.New("type dns requires the dns option")
	}

	for _, option := range []struct {
		name string
		set  bool
	}{
		{"url", wc.URL != ""},
		{"method", wc.Method != ""},
		{"body", wc.Body != ""},
		{"header", len(wc.Header) > 0},
		{"useragent", wc.Useragent != ""},
		{"no_errormail_on_statuscode", len(wc.NoErrorMailOnStatusCode) > 0},
		{"retry_on_match", len(wc.RetryOnMatch) > 0},
		{"skip_soft_error_patterns", wc.SkipSofterrorPatterns},
		{"pattern", wc.Pattern != ""},
		{"extract_body", wc.ExtractBody},
		{"jq", wc.JQ != ""},
		{"html2text", wc.HTML2Text},
		{"parse_rss", wc.ParseRSS},
	} {
		if option.set {
			return fmt.Errorf("%s cannot be used with type dns", option.name)
		}
	}

	var err error
	if wc.DNS.Host, err = dns.NormalizeHost(wc.DNS.Host); err != nil {
		return err
	}
	if wc.DNS.RecordTypes, err = dns.NormalizeRecordTypes(wc.DNS.RecordTypes); err != nil {
		return err
	}
	if wc.DNS.Server != "" {
		if wc.DNS.Server, err = dns.NormalizeServer(wc.DNS.Server); err != nil {
			return err
		}
	}

	// The server is not included on purpose, so switching the resolver keeps the stored records
	wc.URL = fmt.Sprintf("dns:%s?type=%s", wc.DNS.Host, strings.Join(wc.DNS.RecordTypes, ","))
	return nil
}
