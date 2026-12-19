package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Never include upstream bodies or identity-bearing URLs in quota diagnostics.
func readQuotaJSON(req *http.Request, st storage, out any) error {
	req.Header.Set("Authorization", "Bearer "+st.AccessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MiniMaxCode")
	resp, err := httpClient.Do(req)
	if err != nil {
		return errors.New("quota request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("quota HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var envelope struct {
		Status struct{ Code int } `json:"statusInfo"`
		Base   struct {
			Code int `json:"status_code"`
		} `json:"base_resp"`
		Data json.RawMessage `json:"data"`
	}
	if err != nil || json.Unmarshal(raw, &envelope) != nil || envelope.Status.Code != 0 || envelope.Base.Code != 0 {
		return errors.New("quota response unavailable")
	}
	// Some Matrix responses carry membership fields alongside data.
	if json.Unmarshal(raw, out) != nil || (len(envelope.Data) > 0 && json.Unmarshal(envelope.Data, out) != nil) {
		return errors.New("invalid quota response")
	}
	return nil
}

func matrixQuota(ctx context.Context, st storage, path, body string, out any) error {
	now := time.Now()
	_, offset := now.Zone()
	ms, sec := strconv.FormatInt(now.UnixMilli(), 10), strconv.FormatInt(now.Unix(), 10)
	lang, region := langFor(st.Region), "cn"
	if lang == "en" {
		region = "en"
	}
	query := url.Values{
		"device_platform": {"web"}, "biz_id": {"3"}, "app_id": {"3001"}, "version_code": {"22201"},
		"unix": {ms}, "timezone_offset": {strconv.Itoa(offset)}, "sys_language": {lang}, "lang": {lang},
		"device_id": {"0"}, "user_id": {firstNonEmpty(st.UID, "0")}, "client": {"desktop"}, "region": {region}, "is_desktop": {"1"},
	}
	path += "?" + query.Encode()
	method := http.MethodPost
	if body == "" {
		method = http.MethodGet
	}
	origin := strings.TrimSuffix(siteFor(st.Region).cloud, "/minimax-cloud/api/v1")
	req, err := http.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-timestamp", sec)
	req.Header.Set("x-signature", md5Hex(sec+signSalt+body))
	req.Header.Set("yy", md5Hex(url.QueryEscape(path)+"_"+firstNonEmpty(body, "{}")+md5Hex(ms)+signSuffix))
	return readQuotaJSON(req, st, out)
}

type membership struct {
	Subscribed bool   `json:"has_token_plan"`
	Group      string `json:"op_group_id"`
	Type       string `json:"subscription_type"`
	Tier       string `json:"token_plan_tier"`
	Combo      string `json:"token_plan_combo_id"`
}

func fetchMembership(ctx context.Context, st storage) (membership, error) {
	// OAuth storage UID is not the Matrix realUserID.
	st.UID = ""
	var user struct {
		Info struct {
			ID string `json:"realUserID"`
		} `json:"userInfo"`
		Legacy struct {
			ID string `json:"real_user_id"`
		} `json:"user_info"`
	}
	if err := matrixQuota(ctx, st, "/v1/api/user/info", "", &user); err != nil {
		return membership{}, err
	}
	st.UID = firstNonEmpty(user.Info.ID, user.Legacy.ID)
	if st.UID == "" {
		return membership{}, errors.New("missing quota identity")
	}
	var extra struct {
		Workspaces []struct {
			Kind *int            `json:"workspace_type"`
			ID   json.RawMessage `json:"workspace_id"`
			membership
		} `json:"workspaces"`
	}
	if err := matrixQuota(ctx, st, "/matrix/api/v1/user/get_user_extra_info", "{}", &extra); err != nil {
		return membership{}, err
	}
	for _, w := range extra.Workspaces {
		if w.Kind == nil || *w.Kind != 0 || len(w.ID) == 0 {
			continue
		}
		var m membership
		body, _ := json.Marshal(map[string]json.RawMessage{"workspace_id": w.ID})
		err := matrixQuota(ctx, st, "/matrix/api/v1/commerce/get_membership_info", string(body), &m)
		if err != nil && !w.Subscribed {
			return membership{}, err
		}
		m.Subscribed = m.Subscribed || w.Subscribed
		m.Group = firstNonEmpty(w.Group, m.Group)
		m.Type = firstNonEmpty(m.Type, w.Type)
		m.Tier = firstNonEmpty(m.Tier, w.Tier)
		m.Combo = firstNonEmpty(m.Combo, w.Combo)
		return m, nil
	}
	return membership{}, errors.New("missing personal workspace")
}

func fetchPlan(ctx context.Context, st storage) (quotaFetchResponse, error) {
	var out quotaFetchResponse
	m, err := fetchMembership(ctx, st)
	if err != nil || !m.Subscribed {
		return out, err
	}
	name := map[string]string{"mplan": "M Plan", "token_plan": "Token Plan", "agent_plan": "Agent Plan"}[m.Type]
	name = firstNonEmpty(name, "MiniMax Code")
	out.Subscription = &quotaSubscription{Plan: strings.TrimSpace(name + " " + m.Tier), TierName: m.Tier, TierID: m.Combo}
	if m.Group == "" {
		return out, errors.New("missing subscription group")
	}
	origin := "https://www.minimaxi.com"
	if strings.EqualFold(st.Region, "global") {
		origin = "https://platform.minimax.io"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/v1/api/openplatform/coding_plan/remains?business=Agent&device_platform=desktop", nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("X-Group-Id", m.Group)
	var remains struct {
		Models []map[string]any `json:"model_remains"`
	}
	if err := readQuotaJSON(req, st, &remains); err != nil {
		return out, err
	}
	for _, model := range remains.Models {
		id, _ := model["model_name"].(string)
		if !strings.EqualFold(id, "general") {
			continue
		}
		buckets := planBuckets(model, time.Now())
		if len(buckets) > 0 {
			out.Groups = []quotaGroup{{DisplayName: out.Subscription.Plan, Buckets: buckets}}
			return out, nil
		}
	}
	return out, errors.New("missing shared quota")
}

func planBuckets(model map[string]any, now time.Time) []quotaBucket {
	var buckets []quotaBucket
	for _, w := range []struct{ prefix, label, reset string }{
		{"current_interval_", "5h", "remains_time"},
		{"current_weekly_", "weekly", "weekly_remains_time"},
	} {
		b := quotaBucket{Window: w.label}
		if model[w.prefix+"status"] == float64(3) {
			b.RemainingFraction = 1
			b.Description = "不限量"
		} else {
			raw, exists := model[w.prefix+"remaining_percent"]
			pct, ok := raw.(float64)
			if !exists {
				// Legacy usage_count is the remaining count, despite its name.
				total, _ := model[w.prefix+"total_count"].(float64)
				left, found := model[w.prefix+"usage_count"].(float64)
				if !found || total <= 0 {
					continue
				}
				pct, ok = left/total*100, true
			}
			if !ok || pct < 0 || pct > 100 {
				continue
			}
			b.RemainingFraction = pct / 100
			b.Description = fmt.Sprintf("剩余 %g%%", pct)
		}
		if ms, ok := model[w.reset].(float64); ok && ms >= 0 {
			b.ResetTime = now.Add(time.Duration(ms) * time.Millisecond).UTC().Format(time.RFC3339)
		}
		buckets = append(buckets, b)
	}
	return buckets
}
