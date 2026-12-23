package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/firefart/websitewatcher/internal/config"
	"github.com/firefart/websitewatcher/internal/dns"
	"github.com/firefart/websitewatcher/internal/helper"
	httpint "github.com/firefart/websitewatcher/internal/http"
	"github.com/firefart/websitewatcher/internal/webhook"
	"github.com/itchyny/gojq"
	"github.com/mmcdole/gofeed"
)

var (
	emptyLineRegex      = regexp.MustCompile(`(?s)\n\s*\n`)
	trimWhitespaceRegex = regexp.MustCompile(`(?m)^[\s\p{Zs}]+|[\s\p{Zs}]+$`)
)

type Watch struct {
	httpClient *httpint.Client
	dnsClient  *dns.Client // only set on dns watches
	logger     *slog.Logger

	Name                    string
	Cron                    string
	URL                     string
	Description             string
	Method                  string
	Body                    string
	Header                  map[string]string
	AdditionalTo            []string
	NoErrorMailOnStatusCode []int
	Disabled                bool
	Pattern                 string
	Replaces                []Replace
	RetryOnMatch            []string
	compiledRetryOnMatch    []*regexp.Regexp
	SkipSofterrorPatterns   bool
	JQ                      string
	ExtractBody             bool
	UserAgent               string
	RemoveEmptyLines        bool
	TrimWhitespace          bool
	Webhooks                []webhook.Webhook
	HTML2Text               bool
	ParseRSS                bool
	InsecureSkipVerify      bool
	DNSHost                 string
	DNSRecordTypes          []string
}

type Replace struct {
	Pattern     string
	ReplaceWith string
	re          *regexp.Regexp
}

type ReturnObject struct {
	StatusCode int
	Body       []byte
	Duration   time.Duration
	Header     map[string][]string
}

type InvalidResponseError struct {
	ErrorMessage string
	StatusCode   int
	Header       map[string][]string
	Body         []byte
	Duration     time.Duration
}

func (err *InvalidResponseError) Error() string {
	return fmt.Sprintf("got invalid response on http request: message: %s, status: %d, bodylen: %d", err.ErrorMessage, err.StatusCode, len(err.Body))
}

func New(c config.WatchConfig, logger *slog.Logger, httpClient *httpint.Client) Watch {
	w := Watch{
		logger:                  logger,
		httpClient:              httpClient,
		Cron:                    c.Cron,
		Name:                    c.Name,
		URL:                     c.URL,
		Description:             c.Description,
		Method:                  c.Method,
		Body:                    c.Body,
		Header:                  c.Header,
		AdditionalTo:            c.AdditionalTo,
		NoErrorMailOnStatusCode: c.NoErrorMailOnStatusCode,
		Disabled:                c.Disabled,
		Pattern:                 c.Pattern,
		Replaces:                make([]Replace, len(c.Replaces)),
		RetryOnMatch:            c.RetryOnMatch,
		SkipSofterrorPatterns:   c.SkipSofterrorPatterns,
		JQ:                      c.JQ,
		ExtractBody:             c.ExtractBody,
		UserAgent:               c.Useragent,
		RemoveEmptyLines:        c.RemoveEmptyLines,
		TrimWhitespace:          c.TrimWhitespace,
		Webhooks:                make([]webhook.Webhook, len(c.Webhooks)),
		HTML2Text:               c.HTML2Text,
		ParseRSS:                c.ParseRSS,
		InsecureSkipVerify:      c.InsecureSkipVerify,
	}
	if w.Method == "" {
		w.Method = http.MethodGet
	}
	for i, x := range c.Replaces {
		w.Replaces[i] = Replace{
			Pattern:     x.Pattern,
			ReplaceWith: x.ReplaceWith,
			re:          regexp.MustCompile(x.Pattern), // safe: validated at config load time
		}
	}
	for _, p := range c.RetryOnMatch {
		w.compiledRetryOnMatch = append(w.compiledRetryOnMatch, regexp.MustCompile(p)) // safe: validated at config load time
	}
	for i, x := range c.Webhooks {
		w.Webhooks[i] = webhook.Webhook{
			URL:       x.URL,
			Header:    x.Header,
			Method:    x.Method,
			Useragent: x.Useragent,
		}
	}
	return w
}

// NewDNS creates a watch that checks dns records instead of a website
func NewDNS(c config.WatchConfig, logger *slog.Logger, dnsClient *dns.Client) (Watch, error) {
	if c.DNS == nil {
		return Watch{}, errors.New("missing dns config")
	}
	w := New(c, logger, nil)
	w.dnsClient = dnsClient
	w.DNSHost = c.DNS.Host
	w.DNSRecordTypes = c.DNS.RecordTypes
	return w, nil
}

func (w Watch) shouldRetry(ret *ReturnObject, config config.Configuration) (bool, string) {
	// failed dns lookups are returned as errors, there are no soft errors
	if w.dnsClient != nil {
		return false, ""
	}

	if ret.StatusCode != http.StatusOK {
		// non 200 status code, retry
		return true, fmt.Sprintf("statuscode is %d - %s", ret.StatusCode, http.StatusText(ret.StatusCode))
	}

	if len(ret.Body) == 0 {
		return false, "zero length body"
	}

	if !w.SkipSofterrorPatterns {
		// https://github.com/nginx/nginx/blob/master/src/http/ngx_http_special_response.c
		patterns := [...]string{
			"504 - Gateway Time-out",
			"404 - Not Found",
			"503 - Service Unavailable",
			"<h1>503 Service Unavailable</h1>",
			"<h1>403 Forbidden</h1>",
			"<h1>404 Not Found</h1>",
			"<h1>405 Not Allowed</h1>",
			"<h1>429 Too Many Requests</h1>",
			"<h1>500 Internal Server Error</h1>",
			"<h1>502 Bad Gateway</h1>",
			"<h1>503 Service Temporarily Unavailable</h1>",
			"Faithfully yours, nginx.",
			"<!-- a padding to disable MSIE and Chrome friendly error page -->",
		}
		for _, p := range patterns {
			if bytes.Contains(ret.Body, []byte(p)) {
				return true, fmt.Sprintf("matches the hardcoded pattern %q", p)
			}
		}
	}

	for i, re := range config.CompiledRetryOnMatch {
		if re.Match(ret.Body) {
			return true, fmt.Sprintf("matches the global pattern %q", config.RetryOnMatch[i])
		}
	}

	for i, re := range w.compiledRetryOnMatch {
		if re.Match(ret.Body) {
			return true, fmt.Sprintf("matches the pattern %q", w.RetryOnMatch[i])
		}
	}

	// nothing else matched, good request, do not retry
	return false, ""
}

// checkWithRetries runs http.CheckWatch in a loop up to x times (configurable) to retry requests on errors
// it returns the same values as http.CheckWatch
// if the last request still results in an error the error is returned
func (w Watch) checkWithRetries(ctx context.Context, config config.Configuration) (*ReturnObject, error) {
	var ret *ReturnObject
	var err error
	retries := config.Retry.Count
	retryDelay := config.Retry.Delay
	// check with retries
	for i := 1; i <= retries; i++ {
		// no sleep on first try
		if i > 1 {
			if retryDelay > 0 {
				w.logger.Info("retrying", slog.String("name", w.Name), slog.Duration("delay", retryDelay))
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(retryDelay):
				}
			} else {
				w.logger.Info("retrying without delay", slog.String("name", w.Name))
			}
		}
		w.logger.Info("checking watch", slog.String("name", w.Name), slog.Int("try", i))
		ret, err = w.fetch(ctx)
		if err != nil {
			w.logger.Error("received error", slog.String("name", w.Name), slog.String("err", err.Error()))
			if i != retries {
				w.logger.Info("retrying", slog.String("name", w.Name), slog.Int("try", i))
				// only continue if it's not the last retry
				continue
			}
			// return error if still a retry response on the last iteration
			if ret != nil {
				return nil, &InvalidResponseError{
					ErrorMessage: fmt.Sprintf("still an error after %d retries: %v", retries, err),
					StatusCode:   ret.StatusCode,
					Body:         ret.Body,
					Header:       ret.Header,
					Duration:     ret.Duration,
				}
			}
			return nil, &InvalidResponseError{
				ErrorMessage: fmt.Sprintf("still an error after %d retries: %v", retries, err),
			}
		}
		// check for additional errors like soft errors and status codes here
		retryResult, cause := w.shouldRetry(ret, config)

		if retryResult {
			w.logger.Info("retry check", slog.String("name", w.Name), slog.String("cause", cause))
			if i != retries {
				// only continue if it's not the last retry
				continue
			}
			// return error if still a retry response on the last iteration
			return nil, &InvalidResponseError{
				ErrorMessage: fmt.Sprintf("still a response error after %d retries: %s", retries, cause),
				StatusCode:   ret.StatusCode,
				Body:         ret.Body,
				Header:       ret.Header,
				Duration:     ret.Duration,
			}
		}

		// no retry needed, return result
		return ret, nil
	}

	// err still set? return the error
	if err != nil {
		return nil, err
	}

	// if we reach here we still have a soft error after all retries
	return nil, &InvalidResponseError{
		ErrorMessage: "response error after all retries",
		StatusCode:   ret.StatusCode,
		Body:         ret.Body,
		Header:       ret.Header,
		Duration:     ret.Duration,
	}
}

func (w Watch) fetch(ctx context.Context) (*ReturnObject, error) {
	if w.dnsClient != nil {
		return w.doDNS(ctx)
	}
	return w.doHTTP(ctx)
}

// doDNS returns the records as the body. There is no status code on dns lookups so it's left empty.
func (w Watch) doDNS(ctx context.Context) (*ReturnObject, error) {
	start := time.Now()
	records, err := w.dnsClient.Lookup(ctx, w.DNSHost, w.DNSRecordTypes)
	if err != nil {
		return nil, err
	}
	return &ReturnObject{
		Duration: time.Since(start),
		Body:     []byte(records),
	}, nil
}

func (w Watch) doHTTP(ctx context.Context) (*ReturnObject, error) {
	method := http.MethodGet
	if w.Method != "" {
		method = strings.ToUpper(w.Method)
	}

	var requestBody io.Reader
	if w.Body != "" {
		requestBody = strings.NewReader(w.Body)
	}

	req, err := http.NewRequestWithContext(ctx, method, w.URL, requestBody)
	if err != nil {
		return nil, fmt.Errorf("could not create get request for %s: %w", w.URL, err)
	}

	for name, value := range w.Header {
		req.Header.Set(name, value)
	}

	start := time.Now()
	resp, err := w.httpClient.Do(req, w.UserAgent)
	if err != nil {
		return nil, fmt.Errorf("could not get %s: %w", w.URL, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			w.logger.Error("error on body close", slog.String("err", err.Error()))
		}
	}()
	duration := time.Since(start)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("could not read body from %s: %w", w.URL, err)
	}

	return &ReturnObject{
		StatusCode: resp.StatusCode,
		Header:     resp.Header,
		Duration:   duration,
		Body:       body,
	}, nil
}

func (w Watch) Process(ctx context.Context, config config.Configuration) (*ReturnObject, error) {
	ret, err := w.checkWithRetries(ctx, config)
	if err != nil {
		// if we reach here the last retry resulted in an error,
		// or we have another config error
		// the InvalidResponseError is handled by the calling function
		return nil, err
	}

	// first do some extracting and parsing
	switch {
	case w.Pattern != "":
		content, err := helper.ExtractContent(bytes.NewReader(ret.Body), w.Pattern)
		if err != nil {
			return nil, fmt.Errorf("could not extract content with pattern %s: %w", w.Pattern, err)
		}
		ret.Body = []byte(content)
	case w.ExtractBody:
		body, err := helper.ExtractContent(bytes.NewReader(ret.Body), "body")
		if err != nil {
			return nil, fmt.Errorf("could not extract body: %w", err)
		}
		ret.Body = []byte(body)
	}

	w.logger.Debug("after extraction", slog.String("name", w.Name), slog.String("body", string(ret.Body)))

	// seconfly do some replacements and transformations
	// this is done in a separate step to for example extract some json from the body first
	switch {
	case w.JQ != "":
		query, err := gojq.Parse(w.JQ)
		if err != nil {
			return nil, fmt.Errorf("invalid jq query: %w", err)
		}
		var jsonBody any
		if err := json.Unmarshal(ret.Body, &jsonBody); err != nil {
			var body []byte
			if len(ret.Body) > 500 {
				body = ret.Body[:500]
			} else {
				body = ret.Body
			}
			return nil, fmt.Errorf("supplied a jq query but the body is no valid json: %w. Body: %s", err, string(body))
		}
		iter := query.RunWithContext(ctx, jsonBody)
		var newBody []any
		for {
			v, ok := iter.Next()
			if !ok {
				break
			}
			if err, ok := v.(error); ok {
				var body []byte
				if len(ret.Body) > 500 {
					body = ret.Body[:500]
				} else {
					body = ret.Body
				}
				return nil, fmt.Errorf("error while running jq query: %w. Body: %s", err, string(body))
			}
			newBody = append(newBody, v)
		}
		j2, err := json.MarshalIndent(newBody, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("could not remarshal json: %w", err)
		}
		ret.Body = j2
	case w.ParseRSS:
		fp := gofeed.NewParser()
		feed, err := fp.Parse(bytes.NewReader(ret.Body))
		if err != nil {
			return nil, fmt.Errorf("could not parse rss feed: %w", err)
		}
		if feed == nil {
			return nil, errors.New("parsed rss feed is nil")
		}
		s := feedToString(feed)
		ret.Body = []byte(s)
	// convert html to text if requested
	case w.HTML2Text:
		h, err := helper.HTML2Text(bytes.NewReader(ret.Body))
		if err != nil {
			return ret, fmt.Errorf("could not convert html to text: %w", err)
		}
		ret.Body = []byte(h)
	}

	w.logger.Debug("after parsing", slog.String("name", w.Name), slog.String("body", string(ret.Body)))

	for _, replace := range w.Replaces {
		w.logger.Debug("replacing", slog.String("name", w.Name), slog.String("pattern", replace.Pattern), slog.String("replacement", replace.ReplaceWith))
		ret.Body = replace.re.ReplaceAll(ret.Body, []byte(replace.ReplaceWith))
		w.logger.Debug("after replacement", slog.String("pattern", replace.Pattern), slog.String("replacement", replace.ReplaceWith), slog.String("body", string(ret.Body)))
	}

	w.logger.Debug("after replacing", slog.String("name", w.Name), slog.String("body", string(ret.Body)))

	// optionally remove empty lines
	if w.RemoveEmptyLines {
		ret.Body = emptyLineRegex.ReplaceAll(ret.Body, []byte("\n"))
	}

	// optionally trim whitespaces
	if w.TrimWhitespace {
		ret.Body = trimWhitespaceRegex.ReplaceAll(ret.Body, []byte(""))
	}

	w.logger.Debug("final result", slog.String("name", w.Name), slog.String("body", string(ret.Body)))

	return ret, nil
}

func feedToString(feed *gofeed.Feed) string {
	if feed == nil {
		return ""
	}
	var sb strings.Builder
	if feed.Title != "" {
		fmt.Fprintf(&sb, "Title: %s\n", feed.Title)
	}
	if feed.Description != "" {
		fmt.Fprintf(&sb, "Description: %s\n", feed.Description)
	}
	if feed.Link != "" {
		fmt.Fprintf(&sb, "Link: %s\n", feed.Link)
	}
	if feed.FeedLink != "" {
		fmt.Fprintf(&sb, "Feed Link: %s\n", feed.FeedLink)
	}
	if len(feed.Links) > 0 {
		sb.WriteString("Links:\n")
		for _, link := range feed.Links {
			fmt.Fprintf(&sb, "- %s\n", link)
		}
	}
	if feed.Updated != "" {
		fmt.Fprintf(&sb, "Updated: %s\n", feed.Updated)
	}
	if feed.Published != "" {
		fmt.Fprintf(&sb, "Published: %s\n", feed.Published)
	}
	if feed.Author != nil {
		fmt.Fprintf(&sb, "Author: %s\n", feed.Author.Name)
		if feed.Author.Email != "" {
			fmt.Fprintf(&sb, "Author Email: %s\n", feed.Author.Email)
		}
	}
	if len(feed.Authors) > 0 {
		sb.WriteString("Authors:\n")
		for _, author := range feed.Authors {
			fmt.Fprintf(&sb, "- %s\n", author.Name)
			if author.Email != "" {
				fmt.Fprintf(&sb, "  Email: %s\n", author.Email)
			}
		}
	}
	if feed.Language != "" {
		fmt.Fprintf(&sb, "Language: %s\n", feed.Language)
	}
	if feed.Image != nil {
		fmt.Fprintf(&sb, "Image: %s\n", feed.Image.URL)
		if feed.Image.Title != "" {
			fmt.Fprintf(&sb, "Image Title: %s\n", feed.Image.Title)
		}
		if feed.Image.URL != "" {
			fmt.Fprintf(&sb, "Image URL: %s\n", feed.Image.URL)
		}
	}
	if feed.Copyright != "" {
		fmt.Fprintf(&sb, "Copyright: %s\n", feed.Copyright)
	}
	if feed.Generator != "" {
		fmt.Fprintf(&sb, "Generator: %s\n", feed.Generator)
	}
	if len(feed.Categories) > 0 {
		sb.WriteString("Categories:\n")
		for _, category := range feed.Categories {
			fmt.Fprintf(&sb, "- %s\n", category)
		}
	}

	for _, item := range feed.Items {
		sb.WriteString("\n\n\nItem:\n")
		if item.Title != "" {
			fmt.Fprintf(&sb, "Title: %s\n", item.Title)
		}
		if item.Description != "" {
			fmt.Fprintf(&sb, "Description: %s\n", item.Description)
		}
		if item.Content != "" {
			fmt.Fprintf(&sb, "Content: %s\n", item.Content)
		}
		if item.Link != "" {
			fmt.Fprintf(&sb, "Link: %s\n", item.Link)
		}
		if len(item.Links) > 0 {
			sb.WriteString("Links:\n")
			for _, link := range item.Links {
				fmt.Fprintf(&sb, "- %s\n", link)
			}
		}
		if item.Updated != "" {
			fmt.Fprintf(&sb, "Updated: %s\n", item.Updated)
		}
		if item.Published != "" {
			fmt.Fprintf(&sb, "Published: %s\n", item.Published)
		}
		if item.Author != nil {
			fmt.Fprintf(&sb, "Author: %s\n", item.Author.Name)
			if item.Author.Email != "" {
				fmt.Fprintf(&sb, "Author Email: %s\n", item.Author.Email)
			}
		}
		if len(item.Authors) > 0 {
			sb.WriteString("Authors:\n")
			for _, author := range item.Authors {
				fmt.Fprintf(&sb, "- %s\n", author.Name)
				if author.Email != "" {
					fmt.Fprintf(&sb, "  Email: %s\n", author.Email)
				}
			}
		}
		if item.GUID != "" {
			fmt.Fprintf(&sb, "GUID: %s\n", item.GUID)
		}
		if item.Image != nil {
			fmt.Fprintf(&sb, "Image: %s\n", item.Image.URL)
			if item.Image.Title != "" {
				fmt.Fprintf(&sb, "Image Title: %s\n", item.Image.Title)
			}
			if item.Image.URL != "" {
				fmt.Fprintf(&sb, "Image URL: %s\n", item.Image.URL)
			}
		}
		if len(item.Categories) > 0 {
			sb.WriteString("Categories:\n")
			for _, category := range item.Categories {
				fmt.Fprintf(&sb, "- %s\n", category)
			}
		}
	}
	return sb.String()
}
