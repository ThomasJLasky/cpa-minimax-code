package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type quotaTransport func(*http.Request) (*http.Response, error)

func (f quotaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAccountQuota(t *testing.T) {
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	const complete = `{"total_count":2,"details":[{"remaining_amount":"0","granted_amount":"20","consumed_amount":"20","expire_at_ms":1},{"remaining_amount":"40.25","granted_amount":"50","consumed_amount":"9.75"}]}`
	const partial = `{"total_count":21,"details":[]}`
	const mplan = `{"data":{"has_token_plan":true,"subscription_type":"mplan","token_plan_tier":"Build","op_group_id":"other"}}`
	const token = `{"has_token_plan":true,"subscription_type":"token_plan","token_plan_tier":"Max"}`
	const failed = `{"statusInfo":{"code":1},"message":"private"}`
	for _, tc := range []struct {
		name, member, credits, wantPlan string
		wantCredits                     bool
	}{
		{"both", mplan, complete, "M Plan Build", true},
		{"truncated credits", token, partial, "Token Plan Max", false},
		{"membership failure", failed, complete, "", true},
		{"both failed", failed, failed, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient = &http.Client{Transport: quotaTransport(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Authorization") != "Bearer test-access" {
					t.Error("missing OAuth header")
				}
				var body string
				switch req.URL.Path {
				case "/v1/api/user/info":
					if req.URL.Query().Get("user_id") != "0" {
						t.Error("used storage UID")
					}
					body = `{"data":{"userInfo":{"realUserID":"personal-user"}}}`
				case "/matrix/api/v1/user/get_user_extra_info":
					if req.URL.Query().Get("user_id") != "personal-user" || req.Header.Get("yy") == "" {
						t.Error("missing real identity or signature")
					}
					body = `{"workspaces":[{"workspace_type":1,"workspace_id":"team"},{"workspace_type":0,"workspace_id":123,"op_group_id":"personal-group"}]}`
				case "/matrix/api/v1/commerce/get_membership_info":
					raw, _ := io.ReadAll(req.Body)
					if string(raw) != `{"workspace_id":123}` {
						t.Errorf("wrong workspace: %s", raw)
					}
					body = tc.member
				case "/v1/api/openplatform/coding_plan/remains":
					if req.Header.Get("X-Group-Id") != "personal-group" || req.URL.Host != "platform.minimax.io" || req.URL.Query().Get("business") != "Agent" {
						t.Error("wrong quota scope")
					}
					body = `{"model_remains":[{"model_name":"video","current_interval_remaining_percent":1},{"model_name":"general","current_interval_remaining_percent":99,"current_weekly_remaining_percent":81,"remains_time":3600000,"weekly_remains_time":86400000}]}`
				case "/minimax-cloud/api/v1/credit/details":
					if req.URL.Query().Get("page_size") != "100" {
						t.Error("wrong page size")
					}
					body = tc.credits
				default:
					return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			got, err := fetchQuota(context.Background(), storage{Region: "global", UID: "storage-user", AccessToken: "test-access"})
			raw, _ := json.Marshal(got)
			for _, v := range []string{"test-access", "personal-", "private"} {
				if strings.Contains(string(raw)+fmt.Sprint(err), v) {
					t.Fatal("quota leaked sensitive data")
				}
			}
			if (err != nil) != (tc.wantPlan == "" && !tc.wantCredits) {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantPlan != "" {
				if got.Subscription == nil || got.Subscription.Plan != tc.wantPlan || len(got.Groups) == 0 {
					t.Fatalf("plan: %s", raw)
				}
				b := got.Groups[0].Buckets
				if len(b) != 2 || b[0].Window != "5h" || b[0].RemainingFraction != .99 || b[1].Window != "weekly" || b[1].RemainingFraction != .81 {
					t.Fatalf("windows: %s", raw)
				}
				for i, d := range []time.Duration{time.Hour, 24 * time.Hour} {
					reset, e := time.Parse(time.RFC3339, b[i].ResetTime)
					if e != nil || (time.Until(reset)-d).Abs() > 2*time.Second {
						t.Errorf("wrong reset %v", reset)
					}
				}
			} else if got.Subscription != nil {
				t.Fatal("invented subscription")
			}
			if tc.wantCredits {
				if len(got.Summary) == 0 || got.Summary[0].Value != 40.25 || len(got.Groups) == 0 || got.Groups[len(got.Groups)-1].Buckets[0].RemainingFraction != .805 {
					t.Fatalf("credits: %s", raw)
				}
			} else if len(got.Summary) > 0 {
				t.Fatal("reported partial credits")
			}
		})
	}
}

func TestPlanBuckets(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		fraction float64
		desc     string
	}{
		{`{"current_interval_remaining_percent":0}`, 0, "剩余 0%"},
		{`{"current_weekly_status":3}`, 1, "不限量"},
		{`{"current_interval_total_count":10,"current_interval_usage_count":2}`, .2, "剩余 20%"},
		{`{"current_interval_remaining_percent":101,"current_weekly_remaining_percent":null}`, 0, ""},
	} {
		var model map[string]any
		if err := json.Unmarshal([]byte(tc.raw), &model); err != nil {
			t.Fatal(err)
		}
		got := planBuckets(model, time.Time{})
		if tc.desc == "" && len(got) == 0 {
			continue
		}
		if len(got) != 1 || got[0].RemainingFraction != tc.fraction || got[0].Description != tc.desc || got[0].ResetTime != "" {
			t.Errorf("%s: %+v", tc.raw, got)
		}
	}
}
