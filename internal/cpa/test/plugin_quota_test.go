package cpa_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cpa-usage-keeper/internal/cpa"
	"cpa-usage-keeper/internal/cpa/dto/pluginquota"
)

func TestFetchGenericPluginQuota(t *testing.T) {
	bindings, err := pluginquota.ParseBindings("other:other-id")
	if err != nil {
		t.Fatal(err)
	}
	binding, _ := bindings.Lookup("other")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/v8/management/plugins/other-id/quota" || r.Header.Get("Authorization") != "Bearer test" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		switch string(body) {
		case `{"auth_index":"valid"}`:
			io.WriteString(w, `{"groups":[{"displayName":"test","buckets":[{"window":"5h","remainingFraction":0.5}]}],"subscription":{"plan":"secret"},"summary":[{"label":"secret"}]}`)
		case `{"auth_index":"empty"}`:
			io.WriteString(w, `{"groups":[],"subscription":"ignored"}`)
		case `{"auth_index":"bad"}`:
			io.WriteString(w, `{"groups":"private secret"}`)
		case `{"auth_index":"blank"}`:
		case `{"auth_index":"denied"}`:
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `private secret`)
		default:
			t.Errorf("unexpected body: %s", body)
		}
	}))
	defer srv.Close()
	client := cpa.NewClient(srv.URL, "test", time.Second, false)
	for _, tc := range []struct {
		index  string
		status int
		failed bool
		groups int
	}{
		{"valid", 200, false, 1},
		{"empty", 200, false, 0},
		{"bad", 200, true, 0},
		{"blank", 200, true, 0},
		{"denied", 403, true, 0},
	} {
		t.Run(tc.index, func(t *testing.T) {
			res, err := client.FetchGenericPluginQuota(t.Context(), binding, " "+tc.index+" ")
			if res == nil || res.StatusCode != tc.status || res.Path != "/v8/management/plugins/other-id/quota" || (err != nil) != tc.failed {
				t.Fatalf("response = %+v, error = %v", res, err)
			}
			if len(res.Body) != 0 || res.Subscription != nil || len(res.Summary) != 0 || len(res.Groups) != tc.groups {
				t.Fatalf("unexpected response contents: %+v", res)
			}
			if err != nil && (strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), res.Path) || !strings.Contains(err.Error(), fmt.Sprint(tc.status))) {
				t.Fatalf("error lacks diagnostics or leaks body: %v", err)
			}
		})
	}
	if res, err := client.FetchGenericPluginQuota(t.Context(), pluginquota.Binding{}, "valid"); res != nil || err == nil {
		t.Fatal("accepted zero binding")
	}
	if res, err := client.FetchGenericPluginQuota(t.Context(), binding, " "); res != nil || err == nil {
		t.Fatal("accepted empty auth index")
	}
}

func TestFetchPluginQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/v8/management/plugins/omc-zcode-oauth/quota" || r.Header.Get("Authorization") != "Bearer test" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		switch string(body) {
		case `{"auth_index":"z"}`:
			io.WriteString(w, `{"subscription":{"plan":"Coding Pro","tierName":"Coding Plan"},"groups":[{"buckets":[{"window":"5h","remainingFraction":0}]}]}`)
		case `{"auth_index":"denied"}`:
			w.WriteHeader(401)
		default:
			t.Errorf("unexpected body: %s", body)
		}
	}))
	defer srv.Close()
	client := cpa.NewClient(srv.URL, "test", time.Second, false)
	out, err := client.FetchPluginQuota(t.Context(), "zcode", " z ")
	if err != nil || out.Subscription.TierName != "Coding Plan" || *out.Groups[0].Buckets[0].RemainingFraction != 0 {
		t.Fatalf("quota: %+v, %v", out, err)
	}
	if res, err := client.FetchPluginQuota(t.Context(), "zcode", "denied"); err == nil || res.StatusCode != 401 {
		t.Fatalf("management auth: %+v, %v", res, err)
	}
	if res, err := client.FetchPluginQuota(t.Context(), "../other", "z"); err == nil || res != nil {
		t.Fatal("accepted arbitrary plugin")
	}
}
