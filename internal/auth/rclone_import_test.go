package auth

import (
	"strings"
	"testing"
)

func TestRcloneImportExpiry(t *testing.T) {
	for _, tc := range []struct {
		token string
		valid bool
	}{
		{`{"access_token":"a"}`, false},
		{`{"access_token":"a","expiry":"0001-01-01T00:00:00Z"}`, false},
		{`{"access_token":"a","expiry":"2000-01-01T00:00:00Z"}`, false},
		{`{"access_token":"a","expiry":"2099-01-01T00:00:00Z"}`, true},
		{`{"access_token":"a","refresh_token":"r","expiry":"2000-01-01T00:00:00Z"}`, true},
		{`{"refresh_token":"r"}`, true},
	} {
		_, err := ParseRcloneTokenJSON([]byte(tc.token), "cid", "", "https://example.test/token")
		if (err == nil) != tc.valid || (err != nil && !strings.Contains(err.Error(), "expiry")) {
			t.Errorf("token %s: %v", tc.token, err)
		}
	}
}

func TestRcloneSectionRegionAndTenant(t *testing.T) {
	const global = "https://login.microsoftonline.com"
	const china = "https://login.chinacloudapi.cn"
	const custom = "https://issuer.example.test"
	for _, tc := range []struct {
		base, region, tenant, wantBase, wantTenant string
	}{
		{"", "", "", global, "consumers"},
		{"", "", "organizations", global, "organizations"},
		{"", "cn", "", china, "common"},
		{global + "/", "cn", "org.example", china, "org.example"},
		{china, "", "common", china, "common"},
		{custom, "cn", "org.example", custom, "org.example"},
		{china, "", "consumers", "", ""},
		{global, "cn", "Consumers", "", ""},
	} {
		conf := "[od]\nregion = " + tc.region + "\ntenant = " + tc.tenant + "\ntoken = " + `{"refresh_token":"r"}`
		cred, err := ParseRcloneConfSection([]byte(conf), "od", "cid", tc.base)
		if tc.wantBase == "" {
			if err == nil || !strings.Contains(err.Error(), "consumers") {
				t.Errorf("%+v: expected tenant rejection, got %v", tc, err)
			}
			continue
		}
		if err != nil || cred.Tenant != tc.wantTenant || cred.TokenEndpoint != tc.wantBase+"/"+tc.wantTenant+"/oauth2/v2.0/token" {
			t.Errorf("%+v: tenant=%q endpoint=%q err=%v", tc, cred.Tenant, cred.TokenEndpoint, err)
		}
	}
}
