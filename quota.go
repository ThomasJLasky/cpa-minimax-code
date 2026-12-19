package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"
)

// ---------------------------------------------------------------- quota

type quotaDescribeResponse struct {
	SupportedProviders []string `json:"supported_providers,omitempty"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportsReset      bool     `json:"supports_reset,omitempty"`
}

type quotaFetchRequest struct {
	AuthIndex   string            `json:"auth_index"`
	AuthID      string            `json:"auth_id"`
	Provider    string            `json:"provider"`
	StorageJSON []byte            `json:"storage_json,omitempty"`
	Metadata    map[string]any    `json:"metadata,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
}

type quotaMetric struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit,omitempty"`
	Format   string  `json:"format,omitempty"`
	Currency string  `json:"currency,omitempty"`
}

type quotaBucket struct {
	Window            string  `json:"window,omitempty"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
	Description       string  `json:"description,omitempty"`
}

type quotaGroup struct {
	DisplayName string        `json:"displayName,omitempty"`
	Buckets     []quotaBucket `json:"buckets,omitempty"`
}

type quotaSubscription struct {
	Plan     string `json:"plan,omitempty"`
	TierName string `json:"tierName,omitempty"`
	TierID   string `json:"tierId,omitempty"`
}

type quotaFetchResponse struct {
	Subscription *quotaSubscription `json:"subscription,omitempty"`
	Summary      []quotaMetric      `json:"summary,omitempty"`
	Groups       []quotaGroup       `json:"groups,omitempty"`
}

func handleQuotaDescribe() (any, error) {
	return quotaDescribeResponse{
		SupportedProviders: []string{providerKey},
		DisplayName:        "MiniMax Code 额度",
		SupportsReset:      false,
	}, nil
}

func handleQuotaFetch(ctx context.Context, request []byte) (any, error) {
	var req quotaFetchRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	st, errStorage := decodeStorage(req.StorageJSON)
	if errStorage != nil {
		return nil, errStorage
	}
	return fetchQuota(ctx, st)
}

type creditTotals struct {
	Remaining  float64 `json:"remaining"`
	Consumed   float64 `json:"consumed"`
	Granted    float64 `json:"granted"`
	Batches    int     `json:"batches"`
	Expiring   float64 `json:"expiring_7d"`
	NextExpire string  `json:"next_expire,omitempty"`
}

func fetchCredits(ctx context.Context, st storage) (*creditTotals, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, siteFor(st.Region).cloud+"/credit/details?page_size=100", nil)
	if err != nil {
		return nil, err
	}
	var page struct {
		Total   *int `json:"total_count"`
		Details []struct {
			Remaining json.Number `json:"remaining_amount"`
			Granted   json.Number `json:"granted_amount"`
			Consumed  json.Number `json:"consumed_amount"`
			Expire    int64       `json:"expire_at_ms"`
		} `json:"details"`
	}
	if err := readQuotaJSON(req, st, &page); err != nil {
		return nil, err
	}
	if page.Total == nil || *page.Total != len(page.Details) {
		return nil, errors.New("积分明细不完整")
	}
	now := time.Now()
	totals := &creditTotals{Batches: *page.Total}
	var next time.Time
	for _, item := range page.Details {
		left, e1 := item.Remaining.Float64()
		granted, e2 := item.Granted.Float64()
		consumed, e3 := item.Consumed.Float64()
		if e1 != nil || e2 != nil || e3 != nil {
			return nil, errors.New("积分金额缺失")
		}
		exp := time.UnixMilli(item.Expire)
		if item.Expire > 0 && !exp.After(now) {
			continue
		}
		totals.Remaining += left
		totals.Granted += granted
		totals.Consumed += consumed
		if item.Expire > 0 && left > 0 {
			if next.IsZero() || exp.Before(next) {
				next = exp
			}
			if exp.Before(now.Add(7 * 24 * time.Hour)) {
				totals.Expiring += left
			}
		}
	}
	if !next.IsZero() {
		totals.NextExpire = next.Format("2006-01-02 15:04")
	}
	for _, v := range []*float64{&totals.Remaining, &totals.Granted, &totals.Consumed, &totals.Expiring} {
		*v = math.Round(*v*100) / 100
	}
	return totals, nil
}

func fetchQuota(ctx context.Context, st storage) (quotaFetchResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var q *creditTotals
	var creditErr error
	// A slow subscription service must not exhaust the credit request's deadline.
	done := make(chan struct{})
	go func() {
		defer close(done)
		q, creditErr = fetchCredits(ctx, st)
	}()
	out, planErr := fetchPlan(ctx, st)
	<-done
	if creditErr != nil {
		if len(out.Groups) == 0 {
			return out, errors.Join(planErr, creditErr)
		}
		return out, nil
	}
	out.Summary = []quotaMetric{
		{Key: "credits", Label: "积分余额", Value: q.Remaining, Unit: "credits", Format: "number"},
		{Key: "credits_consumed", Label: "已消耗", Value: q.Consumed, Unit: "credits", Format: "number"},
		{Key: "credits_granted", Label: "累计获得", Value: q.Granted, Unit: "credits", Format: "number"},
		{Key: "credit_batches", Label: "积分批次", Value: float64(q.Batches), Format: "number"},
	}
	if q.Expiring > 0 {
		out.Summary = append(out.Summary, quotaMetric{Key: "credits_expiring_7d", Label: "7 天内过期", Value: q.Expiring, Unit: "credits", Format: "number"})
	}
	bucket := quotaBucket{Window: "余额", Description: strconv.FormatFloat(q.Remaining, 'f', -1, 64) + " 积分"}
	if q.Granted > 0 {
		bucket.RemainingFraction = q.Remaining / q.Granted
	}
	if q.NextExpire != "" {
		bucket.Description += "，最近到期 " + q.NextExpire
	}
	out.Groups = append(out.Groups, quotaGroup{DisplayName: "积分", Buckets: []quotaBucket{bucket}})
	return out, nil
}
