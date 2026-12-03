package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestReadAWSCreds(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		env     map[string]string
		wantErr string // "" = ok; "none" = errNoAWSCreds
		wantN   int
	}{
		{"none", map[string]string{}, "none", 0},
		{"whitespace only counts as none", map[string]string{"AWS_ACCESS_KEY_ID": "  "}, "none", 0},
		{"long-lived keys", map[string]string{"AWS_ACCESS_KEY_ID": "AKIA1", "AWS_SECRET_ACCESS_KEY": "s"}, "", 2},
		{"temporary keys", map[string]string{"AWS_ACCESS_KEY_ID": "ASIA1", "AWS_SECRET_ACCESS_KEY": "s", "AWS_SESSION_TOKEN": "t"}, "", 3},
		{"missing secret", map[string]string{"AWS_ACCESS_KEY_ID": "AKIA1"}, "must both be set", 0},
		{"token only", map[string]string{"AWS_SESSION_TOKEN": "t"}, "must both be set", 0},
		{"ASIA without token", map[string]string{"AWS_ACCESS_KEY_ID": "ASIA1", "AWS_SECRET_ACCESS_KEY": "s"}, "temporary", 0},
		{"expired", map[string]string{"AWS_ACCESS_KEY_ID": "AKIA1", "AWS_SECRET_ACCESS_KEY": "s", "AWS_CREDENTIAL_EXPIRATION": "2026-12-03T09:00:00Z"}, "expired", 0},
		{"expiring soon", map[string]string{"AWS_ACCESS_KEY_ID": "AKIA1", "AWS_SECRET_ACCESS_KEY": "s", "AWS_CREDENTIAL_EXPIRATION": "2026-12-03T10:10:00Z"}, "expire in", 0},
		{"bad expiration", map[string]string{"AWS_ACCESS_KEY_ID": "AKIA1", "AWS_SECRET_ACCESS_KEY": "s", "AWS_CREDENTIAL_EXPIRATION": "tomorrow"}, "RFC3339", 0},
		{"valid expiration", map[string]string{"AWS_ACCESS_KEY_ID": "AKIA1", "AWS_SECRET_ACCESS_KEY": "s", "AWS_CREDENTIAL_EXPIRATION": "2026-12-03T14:00:00Z"}, "", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := readAWSCreds(func(k string) string { return tc.env[k] }, now)
			switch tc.wantErr {
			case "":
				if err != nil || len(c.vals) != tc.wantN {
					t.Fatalf("err=%v creds=%v, want %d keys", err, c, tc.wantN)
				}
			case "none":
				if !errors.Is(err, errNoAWSCreds) {
					t.Fatalf("err=%v, want errNoAWSCreds", err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v, want containing %q", err, tc.wantErr)
				}
			}
		})
	}
}
