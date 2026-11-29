package model

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	tokenRecentIPWindowSec   = int64(24 * 3600)
	tokenMaxRecentIPs        = 20
	tokenMaxAllowIPEntries   = 100
	tokenPolicyCacheTTL      = 10 * time.Second
	tokenObserveThrottleSec  = int64(30)
	tokenObserveQueueMaxSize = 2048
)

type NeedTokenTokenRecentIP struct {
	IP         string `json:"ip"`
	LastSeenAt int64  `json:"last_seen_at"`
	HitCount   int64  `json:"hit_count"`
}

// NeedTokenTokenBinding stores device association, request IP observations, and
// whitelist/device block telemetry for an API token without mutating upstream Token columns.
type NeedTokenTokenBinding struct {
	Id                  int    `json:"id" gorm:"primaryKey"`
	TokenId             int    `json:"token_id" gorm:"uniqueIndex;not null"`
	UserId              int    `json:"user_id" gorm:"index;not null"`
	BoundDeviceId       string `json:"bound_device_id" gorm:"type:varchar(128);index"`
	BoundDeviceName     string `json:"bound_device_name" gorm:"type:varchar(128)"`
	BoundDeviceIp       string `json:"bound_device_ip" gorm:"type:varchar(64)"`
	EnforceDeviceIp     bool   `json:"enforce_device_ip"`
	FirstSeenIp         string `json:"first_seen_ip" gorm:"type:varchar(64)"`
	LastUsedIp          string `json:"last_used_ip" gorm:"type:varchar(64)"`
	LastUsedUa          string `json:"last_used_ua" gorm:"type:varchar(255)"`
	LastUsedAt          int64  `json:"last_used_at"`
	RecentIpsJson       string `json:"-" gorm:"type:text"`
	BlockedAttemptCount int64  `json:"blocked_attempt_count"`
	LastBlockedIp       string `json:"last_blocked_ip" gorm:"type:varchar(64)"`
	LastBlockedReason   string `json:"last_blocked_reason" gorm:"type:varchar(64)"`
	LastBlockedAt       int64  `json:"last_blocked_at"`
	CreatedAt           int64  `json:"created_at" gorm:"not null"`
	UpdatedAt           int64  `json:"updated_at" gorm:"not null"`
}

func (NeedTokenTokenBinding) TableName() string {
	return "needtoken_token_bindings"
}

type NeedTokenTokenBindingPatch struct {
	BoundDeviceId   *string `json:"bound_device_id"`
	BoundDeviceName *string `json:"bound_device_name"`
	BoundDeviceIp   *string `json:"bound_device_ip"`
	EnforceDeviceIp *bool   `json:"enforce_device_ip"`
	ResetIpAnomaly  *bool   `json:"reset_ip_anomaly"`
}

func (p NeedTokenTokenBindingPatch) HasChanges() bool {
	return p.BoundDeviceId != nil ||
		p.BoundDeviceName != nil ||
		p.BoundDeviceIp != nil ||
		p.EnforceDeviceIp != nil ||
		(p.ResetIpAnomaly != nil && *p.ResetIpAnomaly)
}

type NeedTokenTokenSecurityView struct {
	DeviceLinked        bool                     `json:"device_linked"`
	BoundDeviceId       string                   `json:"bound_device_id"`
	BoundDeviceName     string                   `json:"bound_device_name"`
	BoundDeviceIp       string                   `json:"bound_device_ip"`
	EnforceDeviceIp     bool                     `json:"enforce_device_ip"`
	WhitelistEnabled    bool                     `json:"whitelist_enabled"`
	WhitelistIps        []string                 `json:"whitelist_ips"`
	WhitelistCount      int                      `json:"whitelist_count"`
	IpMismatch          bool                     `json:"ip_mismatch"`
	IpMismatchReasons   []string                 `json:"ip_mismatch_reasons"`
	RecentIps           []NeedTokenTokenRecentIP `json:"recent_ips"`
	DistinctIpCount24h  int                      `json:"distinct_ip_count_24h"`
	FirstSeenIp         string                   `json:"first_seen_ip"`
	LastUsedIp          string                   `json:"last_used_ip"`
	LastUsedUa          string                   `json:"last_used_ua"`
	LastUsedAt          int64                    `json:"last_used_at"`
	BlockedAttemptCount int64                    `json:"blocked_attempt_count"`
	LastBlockedIp       string                   `json:"last_blocked_ip"`
	LastBlockedReason   string                   `json:"last_blocked_reason"`
	LastBlockedAt       int64                    `json:"last_blocked_at"`
}

type NeedTokenUserTokenSecurityStat struct {
	UserId                 int `json:"user_id"`
	TokenCount             int `json:"token_count"`
	DeviceLinkedTokenCount int `json:"device_linked_token_count"`
	WhitelistTokenCount    int `json:"whitelist_token_count"`
	IpMismatchTokenCount   int `json:"ip_mismatch_token_count"`
	BlockedTokenCount      int `json:"blocked_token_count"`
}

type cachedTokenDevicePolicy struct {
	exists          bool
	boundDeviceId   string
	boundDeviceIp   string
	enforceDeviceIp bool
	expiresAt       time.Time
}

type tokenObservationEvent struct {
	tokenId     int
	userId      int
	clientIp    string
	userAgent   string
	blocked     bool
	blockReason string
	observedAt  int64
}

var (
	tokenPolicyMu      sync.RWMutex
	tokenPolicyCache   = make(map[int]cachedTokenDevicePolicy)
	tokenObserveOnce   sync.Once
	tokenObserveQueue  chan tokenObservationEvent
	tokenThrottleMu    sync.Mutex
	tokenThrottleStamp = make(map[string]int64)
)

func invalidateTokenDevicePolicyCache(tokenId int) {
	if tokenId <= 0 {
		return
	}
	tokenPolicyMu.Lock()
	delete(tokenPolicyCache, tokenId)
	tokenPolicyMu.Unlock()
}

func normalizeSingleIP(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	ip := net.ParseIP(trimmed)
	if ip == nil {
		return "", false
	}
	return ip.String(), true
}

func sameIPAddress(a, b string) bool {
	ipA := net.ParseIP(strings.TrimSpace(a))
	ipB := net.ParseIP(strings.TrimSpace(b))
	if ipA == nil || ipB == nil {
		return strings.TrimSpace(a) != "" && strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return ipA.Equal(ipB)
}

// ValidateAndNormalizeAllowIps validates each IPv4/IPv6 or CIDR rule and joins
// canonical entries with '\n' so model.Token.GetIpLimits() parses them cleanly.
func ValidateAndNormalizeAllowIps(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	normalizedInput := strings.NewReplacer("\r\n", "\n", "\r", "\n", ",", "\n").Replace(*raw)
	seen := make(map[string]struct{})
	entries := make([]string, 0, 8)
	for part := range strings.SplitSeq(normalizedInput, "\n") {
		candidate := strings.TrimSpace(part)
		if candidate == "" {
			continue
		}
		var canonical string
		if strings.Contains(candidate, "/") {
			_, ipNet, err := net.ParseCIDR(candidate)
			if err != nil || ipNet == nil {
				return nil, fmt.Errorf("invalid IP or CIDR in allow_ips: %s", candidate)
			}
			canonical = ipNet.String()
		} else {
			ip := net.ParseIP(candidate)
			if ip == nil {
				return nil, fmt.Errorf("invalid IP or CIDR in allow_ips: %s", candidate)
			}
			canonical = ip.String()
		}
		if _, exists := seen[canonical]; exists {
			continue
		}
		seen[canonical] = struct{}{}
		entries = append(entries, canonical)
		if len(entries) > tokenMaxAllowIPEntries {
			return nil, fmt.Errorf("too many allow_ips rules (max %d)", tokenMaxAllowIPEntries)
		}
	}
	joined := strings.Join(entries, "\n")
	return &joined, nil
}

// ValidateNeedTokenBindingPatch validates device IP format before writing Token or Binding.
func ValidateNeedTokenBindingPatch(patch NeedTokenTokenBindingPatch) error {
	if patch.BoundDeviceIp != nil {
		trimmed := strings.TrimSpace(*patch.BoundDeviceIp)
		if trimmed != "" {
			if _, ok := normalizeSingleIP(trimmed); !ok {
				return fmt.Errorf("invalid bound_device_ip: %s", trimmed)
			}
		}
	}
	if patch.BoundDeviceId != nil && len(strings.TrimSpace(*patch.BoundDeviceId)) > 128 {
		return errors.New("bound_device_id is too long")
	}
	if patch.BoundDeviceName != nil && len(strings.TrimSpace(*patch.BoundDeviceName)) > 128 {
		return errors.New("bound_device_name is too long")
	}
	return nil
}

func parseRecentIPs(raw string, nowUnix int64) []NeedTokenTokenRecentIP {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []NeedTokenTokenRecentIP{}
	}
	var list []NeedTokenTokenRecentIP
	if err := common.UnmarshalJsonStr(trimmed, &list); err != nil || len(list) == 0 {
		return []NeedTokenTokenRecentIP{}
	}
	cutoff := nowUnix - tokenRecentIPWindowSec
	filtered := make([]NeedTokenTokenRecentIP, 0, len(list))
	for i := range list {
		item := list[i]
		if strings.TrimSpace(item.IP) == "" || item.LastSeenAt < cutoff {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func BuildNeedTokenTokenSecurityView(tok *Token, binding *NeedTokenTokenBinding, nowUnix int64) NeedTokenTokenSecurityView {
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	var allowList []string
	if tok != nil {
		allowList = tok.GetIpLimits()
	}
	if allowList == nil {
		allowList = []string{}
	}
	view := NeedTokenTokenSecurityView{
		WhitelistEnabled:  len(allowList) > 0,
		WhitelistIps:      allowList,
		WhitelistCount:    len(allowList),
		IpMismatchReasons: []string{},
		RecentIps:         []NeedTokenTokenRecentIP{},
	}
	if binding == nil {
		return view
	}

	view.BoundDeviceId = strings.TrimSpace(binding.BoundDeviceId)
	view.BoundDeviceName = strings.TrimSpace(binding.BoundDeviceName)
	view.BoundDeviceIp = strings.TrimSpace(binding.BoundDeviceIp)
	view.DeviceLinked = view.BoundDeviceId != ""
	view.EnforceDeviceIp = view.DeviceLinked && binding.EnforceDeviceIp
	view.FirstSeenIp = binding.FirstSeenIp
	view.LastUsedIp = binding.LastUsedIp
	view.LastUsedUa = binding.LastUsedUa
	view.LastUsedAt = binding.LastUsedAt
	view.BlockedAttemptCount = binding.BlockedAttemptCount
	view.LastBlockedIp = binding.LastBlockedIp
	view.LastBlockedReason = binding.LastBlockedReason
	view.LastBlockedAt = binding.LastBlockedAt

	recent := parseRecentIPs(binding.RecentIpsJson, nowUnix)
	view.RecentIps = recent
	view.DistinctIpCount24h = len(recent)

	reasons := make([]string, 0, 3)
	if len(recent) >= 2 {
		reasons = append(reasons, "multi_ip")
	}
	if view.DeviceLinked && view.BoundDeviceIp != "" && view.LastUsedIp != "" && !sameIPAddress(view.BoundDeviceIp, view.LastUsedIp) {
		reasons = append(reasons, "device_ip_drift")
	}
	if binding.BlockedAttemptCount > 0 && binding.LastBlockedAt > 0 && (nowUnix-binding.LastBlockedAt) <= tokenRecentIPWindowSec {
		reasons = append(reasons, "whitelist_blocked")
	}
	view.IpMismatchReasons = reasons
	view.IpMismatch = len(reasons) > 0
	return view
}

func GetNeedTokenTokenBindingByTokenID(tokenId int) (*NeedTokenTokenBinding, error) {
	if DB == nil || tokenId <= 0 {
		return nil, nil
	}
	var rec NeedTokenTokenBinding
	err := DB.Where("token_id = ?", tokenId).First(&rec).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &rec, nil
}

func GetNeedTokenTokenBindingsByTokenIDs(tokenIDs []int) (map[int]*NeedTokenTokenBinding, error) {
	out := make(map[int]*NeedTokenTokenBinding, len(tokenIDs))
	if DB == nil || len(tokenIDs) == 0 {
		return out, nil
	}
	ids := make([]int, 0, len(tokenIDs))
	for _, id := range tokenIDs {
		if id > 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []NeedTokenTokenBinding
	if err := DB.Where("token_id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rec := rows[i]
		out[rec.TokenId] = &rec
	}
	return out, nil
}

func UpsertNeedTokenTokenBinding(tokenId, userId int, patch NeedTokenTokenBindingPatch) (*NeedTokenTokenBinding, error) {
	if DB == nil || tokenId <= 0 || userId <= 0 {
		return nil, nil
	}
	if err := ValidateNeedTokenBindingPatch(patch); err != nil {
		return nil, err
	}
	if !patch.HasChanges() {
		return GetNeedTokenTokenBindingByTokenID(tokenId)
	}

	now := time.Now().Unix()
	var updated NeedTokenTokenBinding
	err := DB.Transaction(func(tx *gorm.DB) error {
		var rec NeedTokenTokenBinding
		qErr := lockForUpdate(tx).Where("token_id = ?", tokenId).First(&rec).Error
		isNew := false
		if qErr != nil {
			if !errors.Is(qErr, gorm.ErrRecordNotFound) {
				return qErr
			}
			isNew = true
			rec = NeedTokenTokenBinding{
				TokenId:   tokenId,
				UserId:    userId,
				CreatedAt: now,
			}
		}

		if patch.BoundDeviceId != nil {
			devID := strings.TrimSpace(*patch.BoundDeviceId)
			rec.BoundDeviceId = devID
			if devID == "" {
				rec.BoundDeviceName = ""
				rec.BoundDeviceIp = ""
				rec.EnforceDeviceIp = false
			}
		}
		if patch.BoundDeviceName != nil && rec.BoundDeviceId != "" {
			rec.BoundDeviceName = strings.TrimSpace(*patch.BoundDeviceName)
		}
		if patch.BoundDeviceIp != nil && rec.BoundDeviceId != "" {
			ipStr := strings.TrimSpace(*patch.BoundDeviceIp)
			if ipStr == "" {
				rec.BoundDeviceIp = ""
			} else if canonical, ok := normalizeSingleIP(ipStr); ok {
				rec.BoundDeviceIp = canonical
			}
		}
		if patch.EnforceDeviceIp != nil {
			rec.EnforceDeviceIp = rec.BoundDeviceId != "" && *patch.EnforceDeviceIp
		}
		if patch.ResetIpAnomaly != nil && *patch.ResetIpAnomaly {
			rec.FirstSeenIp = ""
			rec.LastUsedIp = ""
			rec.LastUsedUa = ""
			rec.LastUsedAt = 0
			rec.RecentIpsJson = ""
			rec.BlockedAttemptCount = 0
			rec.LastBlockedIp = ""
			rec.LastBlockedReason = ""
			rec.LastBlockedAt = 0
		}
		rec.UserId = userId
		rec.UpdatedAt = now

		if isNew {
			if err := tx.Create(&rec).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Model(&rec).Select(
				"user_id",
				"bound_device_id",
				"bound_device_name",
				"bound_device_ip",
				"enforce_device_ip",
				"first_seen_ip",
				"last_used_ip",
				"last_used_ua",
				"last_used_at",
				"recent_ips_json",
				"blocked_attempt_count",
				"last_blocked_ip",
				"last_blocked_reason",
				"last_blocked_at",
				"updated_at",
			).Updates(&rec).Error; err != nil {
				return err
			}
		}
		updated = rec
		return nil
	})
	invalidateTokenDevicePolicyCache(tokenId)
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

func DeleteNeedTokenTokenBinding(tokenId int) error {
	invalidateTokenDevicePolicyCache(tokenId)
	if DB == nil || tokenId <= 0 {
		return nil
	}
	return DB.Where("token_id = ?", tokenId).Delete(&NeedTokenTokenBinding{}).Error
}

func DeleteNeedTokenTokenBindingsByUserID(userId int) error {
	if DB == nil || userId <= 0 {
		return nil
	}
	var rows []NeedTokenTokenBinding
	if err := DB.Select("token_id").Where("user_id = ?", userId).Find(&rows).Error; err == nil {
		for i := range rows {
			invalidateTokenDevicePolicyCache(rows[i].TokenId)
		}
	}
	return DB.Where("user_id = ?", userId).Delete(&NeedTokenTokenBinding{}).Error
}

func loadCachedTokenDevicePolicy(tokenId int) cachedTokenDevicePolicy {
	if DB == nil || tokenId <= 0 {
		return cachedTokenDevicePolicy{}
	}
	now := time.Now()
	tokenPolicyMu.RLock()
	cached, ok := tokenPolicyCache[tokenId]
	tokenPolicyMu.RUnlock()
	if ok && now.Before(cached.expiresAt) {
		return cached
	}

	var rec NeedTokenTokenBinding
	err := DB.Select("bound_device_id, bound_device_ip, enforce_device_ip").
		Where("token_id = ?", tokenId).
		First(&rec).Error
	next := cachedTokenDevicePolicy{expiresAt: now.Add(tokenPolicyCacheTTL)}
	if err == nil {
		next.exists = true
		next.boundDeviceId = strings.TrimSpace(rec.BoundDeviceId)
		next.boundDeviceIp = strings.TrimSpace(rec.BoundDeviceIp)
		next.enforceDeviceIp = next.boundDeviceId != "" && rec.EnforceDeviceIp
	}

	tokenPolicyMu.Lock()
	tokenPolicyCache[tokenId] = next
	tokenPolicyMu.Unlock()
	return next
}

// CheckTokenDeviceIpPolicy verifies enforced bound-device IP restrictions.
// When explicit allowIps are configured and already matched, they remain permitted.
func CheckTokenDeviceIpPolicy(tokenId int, clientIp string, allowIps []string) (bool, string) {
	pol := loadCachedTokenDevicePolicy(tokenId)
	if !pol.exists || !pol.enforceDeviceIp || pol.boundDeviceIp == "" {
		return true, ""
	}
	ip := net.ParseIP(strings.TrimSpace(clientIp))
	if ip == nil {
		return false, "client_ip_unresolved"
	}
	if len(allowIps) > 0 && common.IsIpInCIDRList(ip, allowIps) {
		return true, ""
	}
	if sameIPAddress(pol.boundDeviceIp, clientIp) {
		return true, ""
	}
	return false, "device_ip_mismatch"
}

// RecordTokenRequestObservationSync deterministically persists request IP / UA
// and blocked attempt telemetry for a token.
func RecordTokenRequestObservationSync(tokenId, userId int, clientIp, userAgent string, blocked bool, blockReason string, nowUnix int64) error {
	if DB == nil || tokenId <= 0 || userId <= 0 {
		return nil
	}
	ipStr := strings.TrimSpace(clientIp)
	if canonical, ok := normalizeSingleIP(ipStr); ok {
		ipStr = canonical
	}
	if ipStr == "" {
		return nil
	}
	ua := strings.TrimSpace(userAgent)
	if len(ua) > 250 {
		ua = ua[:250]
	}
	reason := strings.TrimSpace(blockReason)
	if len(reason) > 60 {
		reason = reason[:60]
	}
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}

	return DB.Transaction(func(tx *gorm.DB) error {
		var rec NeedTokenTokenBinding
		err := lockForUpdate(tx).Where("token_id = ?", tokenId).First(&rec).Error
		isNew := false
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			isNew = true
			rec = NeedTokenTokenBinding{
				TokenId:   tokenId,
				UserId:    userId,
				CreatedAt: nowUnix,
			}
		}

		if blocked {
			rec.BlockedAttemptCount++
			rec.LastBlockedIp = ipStr
			rec.LastBlockedReason = reason
			rec.LastBlockedAt = nowUnix
		} else {
			if rec.FirstSeenIp == "" {
				rec.FirstSeenIp = ipStr
			}
			rec.LastUsedIp = ipStr
			if ua != "" {
				rec.LastUsedUa = ua
			}
			rec.LastUsedAt = nowUnix

			recent := parseRecentIPs(rec.RecentIpsJson, nowUnix)
			matched := false
			for i := range recent {
				if sameIPAddress(recent[i].IP, ipStr) {
					recent[i].IP = ipStr
					recent[i].LastSeenAt = nowUnix
					recent[i].HitCount++
					matched = true
					break
				}
			}
			if !matched {
				recent = append([]NeedTokenTokenRecentIP{{
					IP:         ipStr,
					LastSeenAt: nowUnix,
					HitCount:   1,
				}}, recent...)
			}
			slices.SortFunc(recent, func(a, b NeedTokenTokenRecentIP) int {
				if a.LastSeenAt > b.LastSeenAt {
					return -1
				}
				if a.LastSeenAt < b.LastSeenAt {
					return 1
				}
				return 0
			})
			if len(recent) > tokenMaxRecentIPs {
				recent = recent[:tokenMaxRecentIPs]
			}
			if encoded, mErr := common.Marshal(recent); mErr == nil {
				rec.RecentIpsJson = string(encoded)
			}
		}

		rec.UserId = userId
		rec.UpdatedAt = nowUnix
		if isNew {
			return tx.Create(&rec).Error
		}
		return tx.Model(&rec).Select(
			"user_id",
			"first_seen_ip",
			"last_used_ip",
			"last_used_ua",
			"last_used_at",
			"recent_ips_json",
			"blocked_attempt_count",
			"last_blocked_ip",
			"last_blocked_reason",
			"last_blocked_at",
			"updated_at",
		).Updates(&rec).Error
	})
}

func ensureTokenObservationWorker() {
	tokenObserveOnce.Do(func() {
		tokenObserveQueue = make(chan tokenObservationEvent, tokenObserveQueueMaxSize)
		go func() {
			for ev := range tokenObserveQueue {
				_ = RecordTokenRequestObservationSync(
					ev.tokenId,
					ev.userId,
					ev.clientIp,
					ev.userAgent,
					ev.blocked,
					ev.blockReason,
					ev.observedAt,
				)
			}
		}()
	})
}

// RecordTokenRequestObservationAsync throttles high-frequency gateway calls per
// (tokenId, clientIp, blocked) and enqueues persistence without blocking relay traffic.
func RecordTokenRequestObservationAsync(tokenId, userId int, clientIp, userAgent string, blocked bool, blockReason string) {
	if DB == nil || tokenId <= 0 || userId <= 0 {
		return
	}
	ipStr := strings.TrimSpace(clientIp)
	if ipStr == "" {
		return
	}
	nowUnix := time.Now().Unix()
	key := fmt.Sprintf("%d|%s|%t", tokenId, ipStr, blocked)

	tokenThrottleMu.Lock()
	if len(tokenThrottleStamp) > 8192 {
		cutoff := nowUnix - tokenObserveThrottleSec*2
		for k, ts := range tokenThrottleStamp {
			if ts < cutoff {
				delete(tokenThrottleStamp, k)
			}
		}
	}
	lastTs, seen := tokenThrottleStamp[key]
	if !blocked && seen && (nowUnix-lastTs) < tokenObserveThrottleSec {
		tokenThrottleMu.Unlock()
		return
	}
	tokenThrottleStamp[key] = nowUnix
	tokenThrottleMu.Unlock()

	ensureTokenObservationWorker()
	select {
	case tokenObserveQueue <- tokenObservationEvent{
		tokenId:     tokenId,
		userId:      userId,
		clientIp:    ipStr,
		userAgent:   userAgent,
		blocked:     blocked,
		blockReason: blockReason,
		observedAt:  nowUnix,
	}:
	default:
	}
}

func GetNeedTokenUserTokenSecurityStats(userIDs []int) (map[int]NeedTokenUserTokenSecurityStat, error) {
	out := make(map[int]NeedTokenUserTokenSecurityStat, len(userIDs))
	if DB == nil || len(userIDs) == 0 {
		return out, nil
	}
	cleanUserIDs := make([]int, 0, len(userIDs))
	for _, uid := range userIDs {
		if uid > 0 && !slices.Contains(cleanUserIDs, uid) {
			cleanUserIDs = append(cleanUserIDs, uid)
			out[uid] = NeedTokenUserTokenSecurityStat{UserId: uid}
		}
	}
	if len(cleanUserIDs) == 0 {
		return out, nil
	}

	var tokens []Token
	if err := DB.Where("user_id IN ?", cleanUserIDs).Find(&tokens).Error; err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return out, nil
	}
	tokenIDs := make([]int, 0, len(tokens))
	for i := range tokens {
		tokenIDs = append(tokenIDs, tokens[i].Id)
	}
	bindings, err := GetNeedTokenTokenBindingsByTokenIDs(tokenIDs)
	if err != nil {
		return nil, err
	}
	nowUnix := time.Now().Unix()
	for i := range tokens {
		tok := &tokens[i]
		view := BuildNeedTokenTokenSecurityView(tok, bindings[tok.Id], nowUnix)
		stat := out[tok.UserId]
		stat.UserId = tok.UserId
		stat.TokenCount++
		if view.DeviceLinked {
			stat.DeviceLinkedTokenCount++
		}
		if view.WhitelistEnabled {
			stat.WhitelistTokenCount++
		}
		if view.IpMismatch {
			stat.IpMismatchTokenCount++
		}
		if view.BlockedAttemptCount > 0 {
			stat.BlockedTokenCount++
		}
		out[tok.UserId] = stat
	}
	return out, nil
}
