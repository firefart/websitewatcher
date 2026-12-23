package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRetryCountValidation(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		retryJSON   string
		wantErr     bool
		errContains string
	}{
		"positive count is valid": {
			retryJSON: `"retry": {"count": 3, "delay": "1s"},`,
			wantErr:   false,
		},
		"zero count is rejected": {
			retryJSON:   `"retry": {"count": 0, "delay": "1s"},`,
			wantErr:     true,
			errContains: "Count",
		},
		"negative count is rejected": {
			// a negative count previously passed validation (validator's "required" tag only
			// rejects the zero value) and caused a nil pointer dereference in
			// watch.checkWithRetries, since the retry loop never executes for retries <= 0
			retryJSON:   `"retry": {"count": -1, "delay": "1s"},`,
			wantErr:     true,
			errContains: "Count",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			configJSON := `{
				"database": "test.db",
				` + tc.retryJSON + `
				"mail": {
					"server": "smtp.example.com",
					"port": 587,
					"from": {
						"name": "Test",
						"mail": "test@example.com"
					},
					"to": ["recipient@example.com"],
					"retries": 3
				},
				"watches": [{
					"name": "test",
					"url": "https://example.com",
					"cron": "@hourly",
					"method": "GET"
				}]
			}`

			tmpDir := t.TempDir()
			configFile := filepath.Join(tmpDir, "config.json")
			err := os.WriteFile(configFile, []byte(configJSON), 0o644)
			require.NoError(t, err)

			_, err = GetConfig(configFile)

			if tc.wantErr {
				require.Error(t, err)
				if tc.errContains != "" {
					require.Contains(t, err.Error(), tc.errContains)
				}
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestWatchInsecureSkipVerify(t *testing.T) {
	t.Parallel()

	configJSON := `{
		"database": "test.db",
		"mail": {
			"server": "smtp.example.com",
			"port": 587,
			"from": {
				"name": "Test",
				"mail": "test@example.com"
			},
			"to": ["recipient@example.com"],
			"retries": 3
		},
		"watches": [
			{
				"name": "secure",
				"url": "https://example.com",
				"cron": "@hourly",
				"method": "GET"
			},
			{
				"name": "insecure",
				"url": "https://example.com",
				"cron": "@hourly",
				"method": "GET",
				"insecure_skip_verify": true
			}
		]
	}`

	tmpDir := t.TempDir()
	configFile := filepath.Join(tmpDir, "config.json")
	err := os.WriteFile(configFile, []byte(configJSON), 0o644)
	require.NoError(t, err)

	config, err := GetConfig(configFile)
	require.NoError(t, err)
	require.Len(t, config.Watches, 2)
	// certificate verification is enabled by default
	require.False(t, config.Watches[0].InsecureSkipVerify)
	require.True(t, config.Watches[1].InsecureSkipVerify)
}

func TestReplaceConfig(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configJSON  string
		wantErr     bool
		errContains string
	}{
		"Valid replace config": {
			configJSON: `{
				"database": "test.db",
				"mail": {
					"server": "smtp.example.com",
					"port": 587,
					"from": {
						"name": "Test",
						"mail": "test@example.com"
					},
					"to": ["recipient@example.com"],
					"retries": 3
				},
				"watches": [{
					"name": "test",
					"url": "https://example.com",
					"cron": "@hourly",
					"method": "GET",
					"replaces": [{
						"pattern": "old_text",
						"replace_with": "new_text"
					}]
				}]
			}`,
			wantErr: false,
		},
		"Valid replace config with empty replace_with": {
			configJSON: `{
				"database": "test.db",
				"mail": {
					"server": "smtp.example.com",
					"port": 587,
					"from": {
						"name": "Test",
						"mail": "test@example.com"
					},
					"to": ["recipient@example.com"],
					"retries": 3
				},
				"watches": [{
					"name": "test",
					"url": "https://example.com",
					"cron": "@hourly",
					"method": "GET",
					"replaces": [{
						"pattern": "remove_this",
						"replace_with": ""
					}]
				}]
			}`,
			wantErr: false,
		},
		"Valid replace config with multiple replaces": {
			configJSON: `{
				"database": "test.db",
				"mail": {
					"server": "smtp.example.com",
					"port": 587,
					"from": {
						"name": "Test",
						"mail": "test@example.com"
					},
					"to": ["recipient@example.com"],
					"retries": 3
				},
				"watches": [{
					"name": "test",
					"url": "https://example.com",
					"cron": "@hourly",
					"method": "GET",
					"replaces": [
						{
							"pattern": "pattern1",
							"replace_with": "replacement1"
						},
						{
							"pattern": "pattern2",
							"replace_with": "replacement2"
						}
					]
				}]
			}`,
			wantErr: false,
		},
		"Invalid replace config - missing pattern": {
			configJSON: `{
				"database": "test.db",
				"mail": {
					"server": "smtp.example.com",
					"port": 587,
					"from": {
						"name": "Test",
						"mail": "test@example.com"
					},
					"to": ["recipient@example.com"],
					"retries": 3
				},
				"watches": [{
					"name": "test",
					"url": "https://example.com",
					"cron": "@hourly",
					"method": "GET",
					"replaces": [{
						"replace_with": "new_text"
					}]
				}]
			}`,
			wantErr:     true,
			errContains: "Pattern",
		},
		"Invalid replace config - empty pattern": {
			configJSON: `{
				"database": "test.db",
				"mail": {
					"server": "smtp.example.com",
					"port": 587,
					"from": {
						"name": "Test",
						"mail": "test@example.com"
					},
					"to": ["recipient@example.com"],
					"retries": 3
				},
				"watches": [{
					"name": "test",
					"url": "https://example.com",
					"cron": "@hourly",
					"method": "GET",
					"replaces": [{
						"pattern": "",
						"replace_with": "new_text"
					}]
				}]
			}`,
			wantErr:     true,
			errContains: "Pattern",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Create temporary config file
			tmpDir := t.TempDir()
			configFile := filepath.Join(tmpDir, "config.json")
			err := os.WriteFile(configFile, []byte(tc.configJSON), 0o644)
			require.NoError(t, err)

			// Test GetConfig
			config, err := GetConfig(configFile)

			if tc.wantErr {
				require.Error(t, err)
				if tc.errContains != "" {
					require.Contains(t, err.Error(), tc.errContains)
				}
				return
			}

			require.NoError(t, err)
			require.NotEmpty(t, config.Watches)

			// Verify replace configs are properly loaded
			if len(config.Watches[0].Replaces) > 0 {
				for _, replace := range config.Watches[0].Replaces {
					require.NotEmpty(t, replace.Pattern, "Pattern should not be empty")
					// replace_with can be empty (valid use case for removal)
				}
			}
		})
	}
}

func TestDNSWatch(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		watch       string
		wantType    string
		wantURL     string
		wantServer  string
		errContains string
	}{
		"type defaults to http": {
			watch:    `"url": "https://example.com"`,
			wantType: WatchTypeHTTP,
			wantURL:  "https://example.com",
		},
		"valid dns watch is normalized": {
			watch:      `"type": "dns", "dns": {"host": "Example.com.", "record_types": ["txt", "A"], "server": "1.1.1.1"}`,
			wantType:   WatchTypeDNS,
			wantURL:    "dns:example.com?type=A,TXT",
			wantServer: "1.1.1.1:53",
		},
		"generic options are allowed": {
			watch:    `"type": "dns", "dns": {"host": "example.com", "record_types": ["A"]}, "replaces": [{"pattern": "a"}], "trim_whitespace": true`,
			wantType: WatchTypeDNS,
			wantURL:  "dns:example.com?type=A",
		},
		"unknown type": {
			watch:       `"type": "ftp", "url": "https://example.com"`,
			errContains: "Type",
		},
		"http still requires url": {
			watch:       `"type": "http"`,
			errContains: "URL",
		},
		"dns options on http": {
			watch:       `"url": "https://example.com", "dns": {"host": "example.com", "record_types": ["A"]}`,
			errContains: "only be used with type dns",
		},
		"missing dns options": {
			watch:       `"type": "dns"`,
			errContains: "requires the dns option",
		},
		"missing host": {
			watch:       `"type": "dns", "dns": {"record_types": ["A"]}`,
			errContains: "invalid dns host",
		},
		"missing record types": {
			watch:       `"type": "dns", "dns": {"host": "example.com"}`,
			errContains: "at least one dns record type",
		},
		"invalid record type": {
			watch:       `"type": "dns", "dns": {"host": "example.com", "record_types": ["ANY"]}`,
			errContains: "unsupported dns record type",
		},
		"url on dns": {
			watch:       `"type": "dns", "url": "https://example.com", "dns": {"host": "example.com", "record_types": ["A"]}`,
			errContains: "url cannot be used with type dns",
		},
		"jq on dns": {
			watch:       `"type": "dns", "jq": ".", "dns": {"host": "example.com", "record_types": ["A"]}`,
			errContains: "jq cannot be used with type dns",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			configJSON := `{
				"mail": {
					"server": "smtp.example.com",
					"port": 587,
					"from": {"name": "Test", "mail": "test@example.com"},
					"to": ["recipient@example.com"]
				},
				"watches": [{"name": "test", ` + tc.watch + `}]
			}`
			configFile := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(configFile, []byte(configJSON), 0o600))

			c, err := GetConfig(configFile)
			if tc.errContains != "" {
				require.ErrorContains(t, err, tc.errContains)
				return
			}
			require.NoError(t, err)
			require.Len(t, c.Watches, 1)
			require.Equal(t, tc.wantType, c.Watches[0].Type)
			require.Equal(t, tc.wantURL, c.Watches[0].URL)
			if tc.wantServer != "" {
				require.Equal(t, tc.wantServer, c.Watches[0].DNS.Server)
			}
		})
	}
}

func TestSampleConfig(t *testing.T) {
	t.Parallel()

	_, err := GetConfig(filepath.Join("..", "..", "config.sample.json"))
	require.NoError(t, err)
}
