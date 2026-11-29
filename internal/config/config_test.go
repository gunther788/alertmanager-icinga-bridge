// SPDX-License-Identifier: BSD-3-Clause

package config

import (
	"testing"
	"time"
)

func TestCLIConfig(t *testing.T) {
	expectedCert := "testdata/selfsigned.cert.pem"
	expectedKey := "testdata/selfsigned.key.pem"

	cli := CLI{
		TLSKeyPath:          expectedKey,
		TLSCertPath:         expectedCert,
		IcingaCAFile:        expectedCert,
		BearerToken:         []string{"token"},
		ClusterLabel:        "cluster",
		PollInterval:        time.Minute,
		HostRefreshInterval: time.Minute,
	}

	actual, err := NewConfigFromCLI(&cli)

	if err != nil {
		t.Fatal("did not expect error", err)
	}

	if actual.TLSCertPath != expectedCert {
		t.Fatalf("expected %v, got %v", expectedCert, actual.TLSCertPath)
	}

	if actual.TLSKeyPath != expectedKey {
		t.Fatalf("expected %v, got %v", expectedKey, actual.TLSKeyPath)
	}
}

func TestCLIConfig_Validation(t *testing.T) {
	valid := func() CLI {
		return CLI{
			BearerToken:         []string{"t", " u ", ""},
			ClusterLabel:        "cluster",
			PollInterval:        time.Minute,
			HostRefreshInterval: time.Minute,
		}
	}

	testCases := map[string]struct {
		change  func(*CLI)
		wantErr string
	}{
		"valid":               {change: func(*CLI) {}},
		"no tokens":           {change: func(c *CLI) { c.BearerToken = nil }},
		"no poll interval":    {change: func(c *CLI) { c.PollInterval = 0 }, wantErr: "--poll-interval and --host-refresh-interval must be positive"},
		"no refresh interval": {change: func(c *CLI) { c.HostRefreshInterval = 0 }, wantErr: "--poll-interval and --host-refresh-interval must be positive"},
		"no cluster label":    {change: func(c *CLI) { c.ClusterLabel = "" }, wantErr: "--cluster-label must not be empty"},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cli := valid()
			tc.change(&cli)

			got, err := NewConfigFromCLI(&cli)

			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("want error %q, got %v", tc.wantErr, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error %v", err)
			}

			if cli.BearerToken != nil && (len(got.BearerTokens) != 2 || got.BearerTokens[1] != "u") {
				t.Errorf("unexpected tokens %q", got.BearerTokens)
			}
		})
	}
}
