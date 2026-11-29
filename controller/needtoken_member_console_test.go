package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestMemberConsoleLifecycleAndSecurity(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("NEEDTOKEN_LINKING_SECRET", secret)

	origDB := model.DB
	origLogDB := model.LOG_DB
	origNow := accountLinkNow
	origRedis := common.RedisEnabled
	common.RedisEnabled = false
	db, err := gorm.Open(sqlite.Open("file:member_console_test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.NeedTokenTokenBinding{}, &model.Log{}, &model.QuotaData{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.Task{}, &model.Midjourney{}))
	model.DB = db
	model.LOG_DB = db
	fixedNow := time.Now().UTC().Truncate(time.Second)
	accountLinkNow = func() time.Time { return fixedNow }
	t.Cleanup(func() {
		model.DB = origDB
		model.LOG_DB = origLogDB
		accountLinkNow = origNow
		common.RedisEnabled = origRedis
	})

	member := &model.User{Username: "member_a", DisplayName: "Member A", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AffCode: "aff_a"}
	other := &model.User{Username: "member_b", DisplayName: "Member B", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AffCode: "aff_b"}
	admin := &model.User{Username: "root_admin", DisplayName: "Root", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, Group: "default", AffCode: "aff_c"}
	require.NoError(t, db.Create(member).Error)
	require.NoError(t, db.Create(other).Error)
	require.NoError(t, db.Create(admin).Error)

	r := gin.New()
	grp := r.Group("/api/subscription/admin/needtoken-console")
	grp.GET("/users/:id/tokens", MemberConsoleListTokens)
	grp.POST("/users/:id/tokens", MemberConsoleCreateToken)
	grp.PUT("/users/:id/tokens/:token_id", MemberConsoleUpdateToken)
	grp.DELETE("/users/:id/tokens/:token_id", MemberConsoleDeleteToken)
	grp.GET("/users/:id/logs", MemberConsoleListLogs)
	grp.GET("/users/:id/usage", MemberConsoleUsage)
	grp.GET("/users/:id/models", MemberConsoleModels)
	grp.GET("/users/:id/tasks", MemberConsoleListTasks)
	grp.GET("/users/:id/drawings", MemberConsoleListDrawings)
	grp.GET("/users/:id/subscriptions", MemberConsoleSubscriptions)

	doSigned := func(method, target string, body string, ts int64, overrideSig string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		tsStr := strconv.FormatInt(ts, 10)
		sig := overrideSig
		if sig == "" {
			sig = computeMemberConsoleSignature([]byte(secret), method, req.URL.Path, req.URL.RawQuery, tsStr, []byte(body))
		}
		req.Header.Set("X-NeedToken-Timestamp", tsStr)
		req.Header.Set("X-NeedToken-Signature", sig)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. Security checks: bad signature, expired timestamp, admin user blocked.
	badSig := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", "", fixedNow.Unix(), "sha256=deadbeef")
	assert.Equal(t, http.StatusUnauthorized, badSig.Code)

	expired := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", "", fixedNow.Unix()-120, "")
	assert.Equal(t, http.StatusUnauthorized, expired.Code)

	adminBlocked := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(admin.Id)+"/tokens", "", fixedNow.Unix(), "")
	assert.Equal(t, http.StatusForbidden, adminBlocked.Code)

	// 2. Create token for member.
	createRec := doSigned(
		http.MethodPost,
		"/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens",
		`{"name":"Claude Code","unlimited_quota":false,"remain_quota":2500000,"group":"default"}`,
		fixedNow.Unix(),
		"",
	)
	require.Equal(t, http.StatusOK, createRec.Code)
	var createResp struct {
		Success bool `json:"success"`
		Data    struct {
			Key   string                `json:"key"`
			Token memberConsoleTokenDTO `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(createRec.Body.Bytes(), &createResp))
	require.True(t, createResp.Success)
	assert.True(t, len(createResp.Data.Key) > 10)
	assert.Equal(t, "Claude Code", createResp.Data.Token.Name)
	assert.Equal(t, 2500000, createResp.Data.Token.RemainQuota)
	tokenID := createResp.Data.Token.Id
	require.Greater(t, tokenID, 0)

	// 3. List tokens returns created token with sk- key and usable groups.
	listRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, listRec.Code)
	assert.Equal(t, "no-store", listRec.Header().Get("Cache-Control"))
	var listResp struct {
		Success bool `json:"success"`
		Data    struct {
			Items        []memberConsoleTokenDTO `json:"items"`
			UsableGroups map[string]string       `json:"usable_groups"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Data.Items, 1)
	assert.Equal(t, createResp.Data.Key, listResp.Data.Items[0].Key)
	assert.NotEmpty(t, listResp.Data.UsableGroups)

	// 4. Cross-user isolation: other user cannot update or delete member's token.
	crossUpd := doSigned(
		http.MethodPut,
		"/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(other.Id)+"/tokens/"+strconv.Itoa(tokenID),
		`{"name":"Hijacked"}`,
		fixedNow.Unix(),
		"",
	)
	assert.Equal(t, http.StatusNotFound, crossUpd.Code)

	// 5. Update token name & status for owner.
	updRec := doSigned(
		http.MethodPut,
		"/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens/"+strconv.Itoa(tokenID),
		`{"name":"Cursor Key","status":2}`,
		fixedNow.Unix(),
		"",
	)
	require.Equal(t, http.StatusOK, updRec.Code)
	var updResp struct {
		Success bool                  `json:"success"`
		Data    memberConsoleTokenDTO `json:"data"`
	}
	require.NoError(t, common.Unmarshal(updRec.Body.Bytes(), &updResp))
	assert.Equal(t, "Cursor Key", updResp.Data.Name)
	assert.Equal(t, common.TokenStatusDisabled, updResp.Data.Status)

	// 6. Seed logs & quota data and query logs + usage.
	require.NoError(t, db.Create(&model.Log{
		UserId:           member.Id,
		CreatedAt:        fixedNow.Unix() - 600,
		Type:             model.LogTypeConsume,
		ModelName:        "claude-sonnet-4-6",
		TokenName:        "Cursor Key",
		Group:            "default",
		PromptTokens:     1200,
		CompletionTokens: 450,
		Quota:            125000,
		UseTime:          3,
		ChannelId:        99,
		ChannelName:      "secret-internal-channel",
		Other:            `{"billing_source":"wallet"}`,
	}).Error)
	require.NoError(t, db.Create(&model.Log{
		UserId:           member.Id,
		CreatedAt:        fixedNow.Unix() - 500,
		Type:             model.LogTypeConsume,
		ModelName:        "claude-sonnet-4-6",
		TokenName:        "Sub Key",
		Group:            "default",
		PromptTokens:     300,
		CompletionTokens: 100,
		Quota:            50000,
		UseTime:          2,
		ChannelId:        99,
		Other:            `{"billing_source":"subscription","subscription_id":7,"wallet_quota_deducted":12000}`,
	}).Error)
	require.NoError(t, db.Create(&model.Log{
		UserId:           member.Id,
		CreatedAt:        fixedNow.Unix() - 700,
		Type:             model.LogTypeConsume,
		ModelName:        "claude-sonnet-4-6",
		TokenName:        "Legacy Key",
		Group:            "default",
		PromptTokens:     100,
		CompletionTokens: 50,
		Quota:            10000,
		UseTime:          1,
		ChannelId:        99,
	}).Error)
	require.NoError(t, db.Create(&model.QuotaData{
		UserID:    member.Id,
		Username:  member.Username,
		ModelName: "claude-sonnet-4-6",
		CreatedAt: fixedNow.Unix() - 3600,
		TokenUsed: 1650,
		Count:     2,
		Quota:     250000,
	}).Error)

	logsRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/logs?p=1&page_size=20&model_name=claude-sonnet-4-6", "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, logsRec.Code)
	assert.NotContains(t, logsRec.Body.String(), "secret-internal-channel")
	var logsResp struct {
		Success bool `json:"success"`
		Data    struct {
			Items []memberConsoleLogDTO `json:"items"`
			Total int64                 `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(logsRec.Body.Bytes(), &logsResp))
	require.Equal(t, int64(3), logsResp.Data.Total)
	assert.Equal(t, "claude-sonnet-4-6", logsResp.Data.Items[0].ModelName)
	byToken := map[string]memberConsoleLogDTO{}
	for _, it := range logsResp.Data.Items {
		byToken[it.TokenName] = it
	}
	assert.Equal(t, "wallet", byToken["Cursor Key"].BillingSource)
	assert.Equal(t, int64(0), byToken["Cursor Key"].WalletQuotaDeducted)
	assert.Equal(t, "subscription", byToken["Sub Key"].BillingSource)
	assert.Equal(t, int64(12000), byToken["Sub Key"].WalletQuotaDeducted)
	assert.Equal(t, "wallet", byToken["Legacy Key"].BillingSource)

	usageRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/usage?days=7", "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, usageRec.Code)
	var usageResp struct {
		Success bool `json:"success"`
		Data    struct {
			TotalQuota    int64                        `json:"total_quota"`
			TotalRequests int64                        `json:"total_requests"`
			TotalTokens   int64                        `json:"total_tokens"`
			Daily         []memberConsoleUsageDailyDTO `json:"daily"`
			Models        []memberConsoleUsageModelDTO `json:"models"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(usageRec.Body.Bytes(), &usageResp))
	assert.Equal(t, int64(250000), usageResp.Data.TotalQuota)
	assert.Equal(t, int64(2), usageResp.Data.TotalRequests)
	require.Len(t, usageResp.Data.Models, 1)
	assert.Equal(t, "claude-sonnet-4-6", usageResp.Data.Models[0].ModelName)

	// 7. Models, tasks, drawings, and subscriptions endpoints.
	require.NoError(t, db.Create(&model.Task{
		TaskID:    "task_vid_001",
		UserId:    member.Id,
		ChannelId: 99,
		Platform:  "kling",
		Action:    "text2video",
		Status:    model.TaskStatusSuccess,
		Progress:  "100%",
		Quota:     50000,
		CreatedAt: fixedNow.Unix() - 120,
	}).Error)
	require.NoError(t, db.Create(&model.Midjourney{
		MjId:       "mj_draw_001",
		UserId:     member.Id,
		ChannelId:  99,
		Action:     "IMAGINE",
		Status:     "SUCCESS",
		Progress:   "100%",
		Prompt:     "emerald skyline",
		Quota:      25000,
		SubmitTime: fixedNow.Unix() - 180,
	}).Error)

	modelsRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/models", "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, modelsRec.Code)
	assert.Contains(t, modelsRec.Body.String(), `"usable_groups"`)

	tasksRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tasks?p=1&page_size=20", "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, tasksRec.Code)
	assert.Contains(t, tasksRec.Body.String(), `"task_vid_001"`)

	drawingsRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/drawings?p=1&page_size=20", "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, drawingsRec.Code)
	assert.Contains(t, drawingsRec.Body.String(), `"mj_draw_001"`)
	assert.NotContains(t, drawingsRec.Body.String(), `"channel_id"`)

	subsRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/subscriptions", "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, subsRec.Code)
	assert.Contains(t, subsRec.Body.String(), `"all_subscriptions"`)

	// 8. Delete token.
	delRec := doSigned(http.MethodDelete, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens/"+strconv.Itoa(tokenID), "", fixedNow.Unix(), "")
	require.Equal(t, http.StatusOK, delRec.Code)
}

func TestMemberConsoleGroupIsolationAndSubscriptionUnlock(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "fedcba9876543210fedcba9876543210fedcba9876543210"
	t.Setenv("NEEDTOKEN_LINKING_SECRET", secret)

	origDB := model.DB
	origNow := accountLinkNow
	origUsable := setting.UserUsableGroups2JSONString()
	origRatios := ratio_setting.GroupRatio2JSONString()
	origAutoGroups := setting.GetAutoGroups()
	origDefaultAuto := setting.DefaultUseAutoGroup

	db, err := gorm.Open(sqlite.Open("file:member_group_isolation_test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}))
	model.DB = db
	fixedNow := time.Now().UTC().Truncate(time.Second)
	accountLinkNow = func() time.Time { return fixedNow }

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default group"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":0.8,"openai-exclusive-1":0.5}`))
	setting.DefaultUseAutoGroup = false
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["openai-exclusive-1","default"]`))

	t.Cleanup(func() {
		model.DB = origDB
		accountLinkNow = origNow
		_ = setting.UpdateUserUsableGroupsByJSONString(origUsable)
		_ = ratio_setting.UpdateGroupRatioByJSONString(origRatios)
		setting.DefaultUseAutoGroup = origDefaultAuto
		rawAuto, _ := common.Marshal(origAutoGroups)
		_ = setting.UpdateAutoGroupsByJsonString(string(rawAuto))
	})

	member := &model.User{Username: "std_member", DisplayName: "Std", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AffCode: "aff_std"}
	require.NoError(t, db.Create(member).Error)

	r := gin.New()
	grp := r.Group("/api/subscription/admin/needtoken-console")
	grp.GET("/users/:id/tokens", MemberConsoleListTokens)
	grp.POST("/users/:id/tokens", MemberConsoleCreateToken)
	grp.GET("/users/:id/models", MemberConsoleModels)

	doSigned := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		tsStr := strconv.FormatInt(fixedNow.Unix(), 10)
		sig := computeMemberConsoleSignature([]byte(secret), method, req.URL.Path, req.URL.RawQuery, tsStr, []byte(body))
		req.Header.Set("X-NeedToken-Timestamp", tsStr)
		req.Header.Set("X-NeedToken-Signature", sig)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. Standard default user sees only default; vip, auto, and exclusive groups are blocked.
	listRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", "")
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp struct {
		Success bool `json:"success"`
		Data    struct {
			UsableGroups map[string]string `json:"usable_groups"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(listRec.Body.Bytes(), &listResp))
	assert.Contains(t, listResp.Data.UsableGroups, "default")
	assert.NotContains(t, listResp.Data.UsableGroups, "vip")
	assert.NotContains(t, listResp.Data.UsableGroups, "openai-exclusive-1")
	assert.NotContains(t, listResp.Data.UsableGroups, "auto")

	for _, forbiddenGroup := range []string{"vip", "openai-exclusive-1", "auto"} {
		rec := doSigned(http.MethodPost, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", `{"name":"Try","group":"`+forbiddenGroup+`"}`)
		var resp struct {
			Success bool `json:"success"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Success, "group %s must be rejected", forbiddenGroup)
		assert.False(t, service.UserCanUseGroup(member.Id, member.Group, forbiddenGroup))
	}

	// 2. Wildcard/all-group subscription (empty allowed_groups) must NOT unlock restricted exclusive groups.
	wildcardSub := &model.UserSubscription{
		UserId:        member.Id,
		PlanId:        1,
		Status:        "active",
		StartTime:     fixedNow.Unix() - 60,
		EndTime:       fixedNow.Unix() + 3600,
		AmountTotal:   1000000,
		AllowedGroups: "",
	}
	require.NoError(t, db.Create(wildcardSub).Error)
	assert.False(t, service.UserCanUseGroup(member.Id, member.Group, "openai-exclusive-1"))

	// 3. Explicit exclusive-group subscription unlocks group for token creation, models, auth, and auto routing.
	exclSub := &model.UserSubscription{
		UserId:        member.Id,
		PlanId:        2,
		Status:        "active",
		StartTime:     fixedNow.Unix() - 60,
		EndTime:       fixedNow.Unix() + 3600,
		AmountTotal:   2000000,
		AllowedGroups: "openai-exclusive-1",
	}
	require.NoError(t, db.Create(exclSub).Error)

	assert.True(t, service.UserCanUseGroup(member.Id, member.Group, "openai-exclusive-1"))
	assert.False(t, service.UserCanUseGroup(member.Id, member.Group, "vip"))
	assert.Equal(t, []string{"openai-exclusive-1", "default"}, service.GetUserEffectiveAutoGroup(member.Id, member.Group))

	createExcl := doSigned(http.MethodPost, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", `{"name":"Exclusive Key","group":"openai-exclusive-1"}`)
	require.Equal(t, http.StatusOK, createExcl.Code)
	var createExclResp struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(createExcl.Body.Bytes(), &createExclResp))
	assert.True(t, createExclResp.Success)

	// Enabling DefaultUseAutoGroup exposes "auto" based on backend setting.
	setting.DefaultUseAutoGroup = true
	assert.True(t, service.UserCanUseGroup(member.Id, member.Group, "auto"))
	listWithAuto := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", "")
	require.NoError(t, common.Unmarshal(listWithAuto.Body.Bytes(), &listResp))
	assert.Contains(t, listResp.Data.UsableGroups, "openai-exclusive-1")
	assert.Contains(t, listResp.Data.UsableGroups, "auto")
	assert.NotContains(t, listResp.Data.UsableGroups, "vip")

	// 4. Expiring the exclusive subscription revokes access automatically.
	require.NoError(t, db.Model(exclSub).Update("end_time", fixedNow.Unix()-10).Error)
	assert.False(t, service.UserCanUseGroup(member.Id, member.Group, "openai-exclusive-1"))
}

func TestMemberConsoleGroupMetaAndMultiGroupTokenGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "11223344556677889900aabbccddeeff1122334455667788"
	t.Setenv("NEEDTOKEN_LINKING_SECRET", secret)

	origDB := model.DB
	origNow := accountLinkNow
	origRedis := common.RedisEnabled
	origUsable := setting.UserUsableGroups2JSONString()
	origRatios := ratio_setting.GroupRatio2JSONString()
	origDefaultAuto := setting.DefaultUseAutoGroup
	common.RedisEnabled = false

	db, err := gorm.Open(sqlite.Open("file:member_group_meta_test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.Channel{}))
	model.DB = db
	fixedNow := time.Now().UTC().Truncate(time.Second)
	accountLinkNow = func() time.Time { return fixedNow }

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default group"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"ssvip":0.5,"vip":0.8}`))
	setting.DefaultUseAutoGroup = false

	t.Cleanup(func() {
		model.DB = origDB
		accountLinkNow = origNow
		common.RedisEnabled = origRedis
		_ = setting.UpdateUserUsableGroupsByJSONString(origUsable)
		_ = ratio_setting.UpdateGroupRatioByJSONString(origRatios)
		setting.DefaultUseAutoGroup = origDefaultAuto
	})

	member := &model.User{Username: "meta_member", DisplayName: "Meta", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AffCode: "aff_meta"}
	require.NoError(t, db.Create(member).Error)
	require.NoError(t, db.Create(&model.UserSubscription{
		UserId:        member.Id,
		PlanId:        10,
		Status:        "active",
		StartTime:     fixedNow.Unix() - 60,
		EndTime:       fixedNow.Unix() + 3600,
		AmountTotal:   5000000,
		AllowedGroups: "ssvip",
	}).Error)

	prioHigh := int64(10)
	require.NoError(t, db.Create(&model.Channel{
		Name:     "S2-OpenAI 组池",
		Type:     59,
		Key:      "sk-secret-pool",
		Status:   common.ChannelStatusEnabled,
		Group:    "ssvip",
		Models:   "gpt-6.2-sol,gpt-5.4",
		Priority: &prioHigh,
	}).Error)
	// Disabled channel in default must not count as enabled supply.
	require.NoError(t, db.Create(&model.Channel{
		Name:   "Disabled Default",
		Type:   1,
		Key:    "sk-disabled",
		Status: common.ChannelStatusManuallyDisabled,
		Group:  "default",
		Models: "gpt-4o",
	}).Error)
	// Unauthorized vip channel must never leak into member's group_meta.
	require.NoError(t, db.Create(&model.Channel{
		Name:   "Hidden VIP Pool",
		Type:   59,
		Key:    "sk-vip",
		Status: common.ChannelStatusEnabled,
		Group:  "vip",
		Models: "claude-opus-4-6",
	}).Error)

	r := gin.New()
	grp := r.Group("/api/subscription/admin/needtoken-console")
	grp.GET("/users/:id/tokens", MemberConsoleListTokens)
	grp.POST("/users/:id/tokens", MemberConsoleCreateToken)
	grp.PUT("/users/:id/tokens/:token_id", MemberConsoleUpdateToken)
	grp.GET("/users/:id/models", MemberConsoleModels)

	doSigned := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		tsStr := strconv.FormatInt(fixedNow.Unix(), 10)
		sig := computeMemberConsoleSignature([]byte(secret), method, req.URL.Path, req.URL.RawQuery, tsStr, []byte(body))
		req.Header.Set("X-NeedToken-Timestamp", tsStr)
		req.Header.Set("X-NeedToken-Signature", sig)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. List tokens includes group_meta with channel name, ratio, active count, and models; hides vip and secrets.
	listRec := doSigned(http.MethodGet, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens", "")
	require.Equal(t, http.StatusOK, listRec.Code)
	assert.NotContains(t, listRec.Body.String(), "sk-secret-pool")
	assert.NotContains(t, listRec.Body.String(), "Hidden VIP Pool")
	var listResp struct {
		Success bool `json:"success"`
		Data    struct {
			GroupMeta  map[string]memberConsoleGroupMetaDTO `json:"group_meta"`
			GroupRatio map[string]float64                   `json:"group_ratio"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Contains(t, listResp.Data.GroupMeta, "ssvip")
	require.Contains(t, listResp.Data.GroupMeta, "default")
	assert.NotContains(t, listResp.Data.GroupMeta, "vip")
	assert.Equal(t, "S2-OpenAI 组池", listResp.Data.GroupMeta["ssvip"].DisplayName)
	assert.Equal(t, 0.5, listResp.Data.GroupMeta["ssvip"].Ratio)
	assert.Equal(t, 1, listResp.Data.GroupMeta["ssvip"].EnabledChannelCount)
	assert.Equal(t, []string{"gpt-5.4", "gpt-6.2-sol"}, listResp.Data.GroupMeta["ssvip"].Models)
	assert.Equal(t, 0, listResp.Data.GroupMeta["default"].EnabledChannelCount)

	// 2. Explicit multi-group token works even when DefaultUseAutoGroup=false.
	multiRec := doSigned(http.MethodPost, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens",
		`{"name":"Multi Group Key","group":"auto","auto_groups":["ssvip","default"],"model_limits_enabled":false}`)
	require.Equal(t, http.StatusOK, multiRec.Code)
	var multiResp struct {
		Success bool `json:"success"`
		Data    struct {
			Token memberConsoleTokenDTO `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(multiRec.Body.Bytes(), &multiResp))
	require.True(t, multiResp.Success)
	assert.Equal(t, "auto", multiResp.Data.Token.Group)
	assert.Equal(t, []string{"ssvip", "default"}, multiResp.Data.Token.AutoGroups)
	assert.True(t, multiResp.Data.Token.CrossGroupRetry)

	// 3. Smuggling unauthorized group in auto_groups is strictly rejected.
	smuggleRec := doSigned(http.MethodPost, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens",
		`{"name":"Bad Multi","group":"auto","auto_groups":["ssvip","vip"]}`)
	var smuggleResp struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(smuggleRec.Body.Bytes(), &smuggleResp))
	assert.False(t, smuggleResp.Success)

	// 4. Single-item auto_groups normalizes cleanly to a direct group token.
	updRec := doSigned(http.MethodPut, "/api/subscription/admin/needtoken-console/users/"+strconv.Itoa(member.Id)+"/tokens/"+strconv.Itoa(multiResp.Data.Token.Id),
		`{"group":"auto","auto_groups":["ssvip"]}`)
	require.Equal(t, http.StatusOK, updRec.Code)
	var updResp struct {
		Success bool                  `json:"success"`
		Data    memberConsoleTokenDTO `json:"data"`
	}
	require.NoError(t, common.Unmarshal(updRec.Body.Bytes(), &updResp))
	require.True(t, updResp.Success)
	assert.Equal(t, "ssvip", updResp.Data.Group)
	assert.Empty(t, updResp.Data.AutoGroups)
	assert.False(t, updResp.Data.CrossGroupRetry)
}

func TestMemberConsoleWalletLookupOp(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("NEEDTOKEN_LINKING_SECRET", secret)

	origDB := model.DB
	origLogDB := model.LOG_DB
	origNow := accountLinkNow
	origRedis := common.RedisEnabled
	common.RedisEnabled = false
	db, err := gorm.Open(sqlite.Open("file:member_console_wallet_op_test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.ExternalGrant{}, &model.Log{}))
	model.DB = db
	model.LOG_DB = db
	fixedNow := time.Now().UTC().Truncate(time.Second)
	accountLinkNow = func() time.Time { return fixedNow }
	t.Cleanup(func() {
		model.DB = origDB
		model.LOG_DB = origLogDB
		accountLinkNow = origNow
		common.RedisEnabled = origRedis
	})

	member := &model.User{
		Username:    "wallet-op-member",
		Password:    "hashed-password",
		DisplayName: "Wallet Op Member",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		AffCode:     "aff_wallet_op",
		Quota:       8000,
	}
	require.NoError(t, model.DB.Create(member).Error)

	_, err = model.ApplyExternalWalletDebit(t.Context(), member.Id, 2000, true, "order:55:debit:op1", "checkout")
	require.NoError(t, err)

	r := gin.New()
	r.GET("/api/subscription/admin/needtoken-console/users/:id/wallet/ops", MemberConsoleWalletLookupOp)

	doSignedGet := func(rawQuery string) *httptest.ResponseRecorder {
		reqPath := "/api/subscription/admin/needtoken-console/users/" + strconv.Itoa(member.Id) + "/wallet/ops"
		ts := strconv.FormatInt(fixedNow.Unix(), 10)
		sig := computeMemberConsoleSignature([]byte(secret), http.MethodGet, reqPath, rawQuery, ts, nil)
		target := reqPath
		if rawQuery != "" {
			target += "?" + rawQuery
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-NeedToken-Timestamp", ts)
		req.Header.Set("X-NeedToken-Signature", sig)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	foundRec := doSignedGet("operation_id=order:55:debit:op1&kind=wallet_debit")
	require.Equal(t, http.StatusOK, foundRec.Code)
	var foundResp struct {
		Success bool                         `json:"success"`
		Data    model.ExternalWalletOpStatus `json:"data"`
	}
	require.NoError(t, common.Unmarshal(foundRec.Body.Bytes(), &foundResp))
	assert.True(t, foundResp.Success)
	assert.True(t, foundResp.Data.Found)
	assert.Equal(t, "debited", foundResp.Data.Status)
	assert.Equal(t, 2000, foundResp.Data.AppliedQuota)
	assert.Equal(t, 6000, foundResp.Data.BalanceQuota)

	missingRec := doSignedGet("operation_id=order:55:debit:never_committed&kind=wallet_debit")
	require.Equal(t, http.StatusOK, missingRec.Code)
	var missingResp struct {
		Success bool                         `json:"success"`
		Data    model.ExternalWalletOpStatus `json:"data"`
	}
	require.NoError(t, common.Unmarshal(missingRec.Body.Bytes(), &missingResp))
	assert.True(t, missingResp.Success)
	assert.False(t, missingResp.Data.Found)
	assert.Equal(t, "not_found", missingResp.Data.Status)
	assert.Equal(t, 6000, missingResp.Data.BalanceQuota)
}

func TestAdminListBillingShortfalls(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origDB := model.DB
	db, err := gorm.Open(sqlite.Open("file:admin_billing_shortfalls_test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.NeedTokenBillingShortfall{}))
	model.DB = db
	t.Cleanup(func() { model.DB = origDB })

	require.NoError(t, model.RecordBillingShortfall(t.Context(), model.NeedTokenBillingShortfall{
		OperationId:         "shortfall:ctrl-1",
		RequestId:           "req-ctrl-1",
		UserId:              42,
		ActualQuota:         60,
		SubscriptionCharged: 15,
		WalletCharged:       15,
		CollectedQuota:      30,
		UnbilledQuota:       30,
		Reason:              "wallet_exhausted",
	}))

	r := gin.New()
	r.GET("/api/subscription/admin/billing-shortfalls", AdminListBillingShortfalls)
	req := httptest.NewRequest(http.MethodGet, "/api/subscription/admin/billing-shortfalls?user_id=42", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Success bool                              `json:"success"`
		Data    model.BillingShortfallQueryResult `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.Equal(t, int64(1), resp.Data.Total)
	assert.Equal(t, int64(30), resp.Data.TotalUnbilledQuota)
	require.Len(t, resp.Data.Items, 1)
	assert.Equal(t, int64(60), resp.Data.Items[0].ActualQuota)
}

func TestMemberConsoleLogsBalanceAfterQuotaReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("NEEDTOKEN_LINKING_SECRET", secret)

	origDB := model.DB
	origLogDB := model.LOG_DB
	origNow := accountLinkNow
	origRedis := common.RedisEnabled
	common.RedisEnabled = false
	db, err := gorm.Open(sqlite.Open("file:member_console_logs_replay?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Log{}))
	model.DB = db
	model.LOG_DB = db
	fixedNow := time.Now().UTC().Truncate(time.Second)
	accountLinkNow = func() time.Time { return fixedNow }
	t.Cleanup(func() {
		model.DB = origDB
		model.LOG_DB = origLogDB
		accountLinkNow = origNow
		common.RedisEnabled = origRedis
	})

	member := &model.User{
		Username:    "member_replay",
		DisplayName: "Replay",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AffCode:     "aff_r",
		Quota:       3000,
	}
	require.NoError(t, db.Create(member).Error)

	// 按时间/ID 从旧到新：
	// 1. 纯钱包消费 1000 -> after 2500
	// 2. 充值 2000 -> after 4500
	// 3. 纯套餐消费（不扣钱包）500 -> 不影响钱包余额
	// 4. 套餐超额扣钱包 1500 -> after 3000 (= current user.Quota)
	require.NoError(t, db.Create(&model.Log{
		UserId: member.Id, CreatedAt: fixedNow.Unix() - 400, Type: model.LogTypeConsume,
		ModelName: "gpt-4o", TokenName: "Key1", Quota: 1000, Other: `{"billing_source":"wallet"}`,
	}).Error)
	require.NoError(t, db.Create(&model.Log{
		UserId: member.Id, CreatedAt: fixedNow.Unix() - 300, Type: model.LogTypeTopup,
		Quota: 2000, Content: "topup",
	}).Error)
	require.NoError(t, db.Create(&model.Log{
		UserId: member.Id, CreatedAt: fixedNow.Unix() - 200, Type: model.LogTypeConsume,
		ModelName: "claude-sonnet-4-6", TokenName: "SubPure", Quota: 500, Other: `{"billing_source":"subscription","subscription_id":9}`,
	}).Error)
	require.NoError(t, db.Create(&model.Log{
		UserId: member.Id, CreatedAt: fixedNow.Unix() - 100, Type: model.LogTypeConsume,
		ModelName: "claude-sonnet-4-6", TokenName: "SubOverflow", Quota: 4000, Other: `{"billing_source":"subscription","subscription_id":9,"wallet_quota_deducted":1500}`,
	}).Error)

	r := gin.New()
	r.GET("/api/subscription/admin/needtoken-console/users/:id/logs", MemberConsoleListLogs)

	targetPath := "/api/subscription/admin/needtoken-console/users/" + strconv.Itoa(member.Id) + "/logs"
	rawQuery := "p=1&page_size=20&type=2"
	ts := strconv.FormatInt(fixedNow.Unix(), 10)
	sig := computeMemberConsoleSignature([]byte(secret), http.MethodGet, targetPath, rawQuery, ts, nil)
	req := httptest.NewRequest(http.MethodGet, targetPath+"?"+rawQuery, nil)
	req.Header.Set("X-NeedToken-Timestamp", ts)
	req.Header.Set("X-NeedToken-Signature", sig)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Items     []memberConsoleLogDTO `json:"items"`
			Total     int64                 `json:"total"`
			UserQuota int                   `json:"user_quota"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.Equal(t, 3000, resp.Data.UserQuota)
	require.Equal(t, int64(3), resp.Data.Total)

	byToken := map[string]memberConsoleLogDTO{}
	for _, it := range resp.Data.Items {
		byToken[it.TokenName] = it
	}
	require.NotNil(t, byToken["SubOverflow"].BalanceAfterQuota)
	assert.Equal(t, int64(3000), *byToken["SubOverflow"].BalanceAfterQuota)
	assert.Nil(t, byToken["SubPure"].BalanceAfterQuota)
	require.NotNil(t, byToken["Key1"].BalanceAfterQuota)
	assert.Equal(t, int64(2500), *byToken["Key1"].BalanceAfterQuota)
}

func TestMemberConsoleTokenDeviceWhitelistAndIPAnomaly(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("NEEDTOKEN_LINKING_SECRET", secret)

	origDB := model.DB
	origNow := accountLinkNow
	origRedis := common.RedisEnabled
	common.RedisEnabled = false
	db, err := gorm.Open(sqlite.Open("file:member_console_token_sec_test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.NeedTokenTokenBinding{}, &model.UserSubscription{}, &model.SubscriptionPlan{}))
	model.DB = db
	fixedNow := time.Now().UTC().Truncate(time.Second)
	accountLinkNow = func() time.Time { return fixedNow }
	t.Cleanup(func() {
		model.DB = origDB
		accountLinkNow = origNow
		common.RedisEnabled = origRedis
	})

	member := &model.User{
		Username:    "sec_member",
		DisplayName: "Sec Member",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AffCode:     "aff_sec",
	}
	require.NoError(t, db.Create(member).Error)

	r := gin.New()
	grp := r.Group("/api/subscription/admin/needtoken-console")
	grp.GET("/users/:id/tokens", MemberConsoleListTokens)
	grp.POST("/users/:id/tokens", MemberConsoleCreateToken)
	grp.PUT("/users/:id/tokens/:token_id", MemberConsoleUpdateToken)
	grp.DELETE("/users/:id/tokens/:token_id", MemberConsoleDeleteToken)
	r.POST("/api/subscription/admin/needtoken-user-token-stats", OpsNeedTokenUserTokenSecurityStats)

	doConsole := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		ts := strconv.FormatInt(fixedNow.Unix(), 10)
		sig := computeMemberConsoleSignature([]byte(secret), method, req.URL.Path, req.URL.RawQuery, ts, []byte(body))
		req.Header.Set("X-NeedToken-Timestamp", ts)
		req.Header.Set("X-NeedToken-Signature", sig)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	userTokensPath := "/api/subscription/admin/needtoken-console/users/" + strconv.Itoa(member.Id) + "/tokens"

	// 1. Invalid allow_ips must fail validation.
	badCreate := doConsole(http.MethodPost, userTokensPath, `{"name":"BadIP","group":"default","allow_ips":"not-an-ip"}`)
	require.Equal(t, http.StatusOK, badCreate.Code)
	var badResp struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(badCreate.Body.Bytes(), &badResp))
	assert.False(t, badResp.Success)

	// 2. Create token with device binding + CIDR/IP whitelist.
	goodCreate := doConsole(http.MethodPost, userTokensPath, `{
		"name":"Cursor Mac",
		"group":"default",
		"allow_ips":"203.0.113.10, 198.51.100.0/24",
		"bound_device_id":"dev_mac_01",
		"bound_device_name":"MacBook Pro · Chrome",
		"bound_device_ip":"203.0.113.10",
		"enforce_device_ip":true
	}`)
	require.Equal(t, http.StatusOK, goodCreate.Code)
	var createResp struct {
		Success bool `json:"success"`
		Data    struct {
			Key   string                `json:"key"`
			Token memberConsoleTokenDTO `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(goodCreate.Body.Bytes(), &createResp))
	require.True(t, createResp.Success)
	tok := createResp.Data.Token
	assert.True(t, tok.DeviceLinked)
	assert.Equal(t, "dev_mac_01", tok.BoundDeviceId)
	assert.Equal(t, "MacBook Pro · Chrome", tok.BoundDeviceName)
	assert.Equal(t, "203.0.113.10", tok.BoundDeviceIp)
	assert.True(t, tok.EnforceDeviceIp)
	assert.True(t, tok.WhitelistEnabled)
	assert.Equal(t, 2, tok.WhitelistCount)
	assert.Equal(t, []string{"203.0.113.10", "198.51.100.0/24"}, tok.WhitelistIps)
	assert.False(t, tok.IpMismatch)

	// 3. EnforceDeviceIp check: bound IP allowed, explicit CIDR allowed, random IP rejected.
	allowed, reason := model.CheckTokenDeviceIpPolicy(tok.Id, "203.0.113.10", tok.WhitelistIps)
	assert.True(t, allowed)
	assert.Empty(t, reason)

	allowedCIDR, _ := model.CheckTokenDeviceIpPolicy(tok.Id, "198.51.100.42", tok.WhitelistIps)
	assert.True(t, allowedCIDR)

	deniedOther, denyReason := model.CheckTokenDeviceIpPolicy(tok.Id, "192.0.2.99", nil)
	assert.False(t, deniedOther)
	assert.Equal(t, "device_ip_mismatch", denyReason)

	// 4. Record multi-IP + drift + blocked observations and verify ip_mismatch detection.
	nowUnix := time.Now().Unix()
	require.NoError(t, model.RecordTokenRequestObservationSync(tok.Id, member.Id, "203.0.113.10", "claude-code/1.0", false, "", nowUnix-60))
	require.NoError(t, model.RecordTokenRequestObservationSync(tok.Id, member.Id, "198.51.100.42", "Cursor/0.48", false, "", nowUnix-30))
	require.NoError(t, model.RecordTokenRequestObservationSync(tok.Id, member.Id, "192.0.2.99", "curl/8.0", true, "whitelist_denied", nowUnix-10))

	listRec := doConsole(http.MethodGet, userTokensPath, "")
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp struct {
		Success bool `json:"success"`
		Data    struct {
			Items []memberConsoleTokenDTO `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Data.Items, 1)
	observed := listResp.Data.Items[0]
	assert.True(t, observed.IpMismatch)
	assert.Equal(t, 2, observed.DistinctIpCount24h)
	assert.Equal(t, int64(1), observed.BlockedAttemptCount)
	assert.Equal(t, "192.0.2.99", observed.LastBlockedIp)
	assert.Equal(t, []string{"multi_ip", "device_ip_drift", "whitelist_blocked"}, observed.IpMismatchReasons)

	// 5. Ops batch stats endpoint reflects security posture.
	statsBody := `{"user_ids":[` + strconv.Itoa(member.Id) + `]}`
	statsPath := "/api/subscription/admin/needtoken-user-token-stats"
	ts := strconv.FormatInt(fixedNow.Unix(), 10)
	opsSig := computeOpsUserAdminSignature([]byte(secret), http.MethodPost, statsPath, ts, []byte(statsBody))
	statsReq := httptest.NewRequest(http.MethodPost, statsPath, bytes.NewBufferString(statsBody))
	statsReq.Header.Set("Content-Type", "application/json")
	statsReq.Header.Set("X-NeedToken-Timestamp", ts)
	statsReq.Header.Set("X-NeedToken-Signature", opsSig)
	statsRec := httptest.NewRecorder()
	r.ServeHTTP(statsRec, statsReq)
	require.Equal(t, http.StatusOK, statsRec.Code)
	var statsResp struct {
		Success bool `json:"success"`
		Data    struct {
			Stats map[string]model.NeedTokenUserTokenSecurityStat `json:"stats"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(statsRec.Body.Bytes(), &statsResp))
	require.True(t, statsResp.Success)
	st := statsResp.Data.Stats[strconv.Itoa(member.Id)]
	assert.Equal(t, 1, st.TokenCount)
	assert.Equal(t, 1, st.DeviceLinkedTokenCount)
	assert.Equal(t, 1, st.WhitelistTokenCount)
	assert.Equal(t, 1, st.IpMismatchTokenCount)
	assert.Equal(t, 1, st.BlockedTokenCount)

	// 6. Reset IP anomaly + unbind device clears mismatch & association.
	updRec := doConsole(http.MethodPut, userTokensPath+"/"+strconv.Itoa(tok.Id), `{"reset_ip_anomaly":true,"bound_device_id":"","allow_ips":""}`)
	require.Equal(t, http.StatusOK, updRec.Code)
	var updResp struct {
		Success bool                  `json:"success"`
		Data    memberConsoleTokenDTO `json:"data"`
	}
	require.NoError(t, common.Unmarshal(updRec.Body.Bytes(), &updResp))
	require.True(t, updResp.Success)
	assert.False(t, updResp.Data.DeviceLinked)
	assert.False(t, updResp.Data.WhitelistEnabled)
	assert.False(t, updResp.Data.IpMismatch)
	assert.Equal(t, int64(0), updResp.Data.BlockedAttemptCount)
}

func TestNeedTokenTokenBindingMigrationUpgradeAndIdempotency(t *testing.T) {
	runDialect := func(t *testing.T, db *gorm.DB, dialect common.DatabaseType) {
		t.Helper()
		origDB, origLogDB := model.DB, model.LOG_DB
		origMain, origLog := common.MainDatabaseType(), common.LogDatabaseType()
		origRedis := common.RedisEnabled
		model.DB, model.LOG_DB = db, db
		common.SetDatabaseTypes(dialect, dialect)
		common.RedisEnabled = false
		t.Cleanup(func() {
			model.DB, model.LOG_DB = origDB, origLogDB
			common.SetDatabaseTypes(origMain, origLog)
			common.RedisEnabled = origRedis
		})

		// 1. Simulate a pre-upgrade database containing User + Token rows without NeedTokenTokenBinding.
		_ = db.Migrator().DropTable(&model.NeedTokenTokenBinding{}, &model.Token{}, &model.User{})
		require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}))
		require.False(t, db.Migrator().HasTable(&model.NeedTokenTokenBinding{}))

		legacyUser := model.User{
			Username: "legacy_u_" + string(dialect),
			Password: "hashed-password",
			Role:     common.RoleCommonUser,
			Status:   common.UserStatusEnabled,
			Group:    "default",
			AffCode:  "lg_" + string(dialect),
		}
		require.NoError(t, db.Create(&legacyUser).Error)
		allowIP := "203.0.113.10"
		legacyTok := model.Token{
			UserId:      legacyUser.Id,
			Key:         "sk-legacy-tok-" + string(dialect) + "-0123456789",
			Name:        "Legacy Key",
			Status:      common.TokenStatusEnabled,
			Group:       "default",
			RemainQuota: 100000,
			AllowIps:    &allowIP,
		}
		require.NoError(t, db.Create(&legacyTok).Error)

		// 2. Upgrade migration run twice to prove idempotency and preservation of existing rows.
		require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.NeedTokenTokenBinding{}))
		require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.NeedTokenTokenBinding{}))
		require.True(t, db.Migrator().HasTable(&model.NeedTokenTokenBinding{}))

		var preservedTok model.Token
		require.NoError(t, db.First(&preservedTok, legacyTok.Id).Error)
		assert.Equal(t, "Legacy Key", preservedTok.Name)
		require.NotNil(t, preservedTok.AllowIps)
		assert.Equal(t, "203.0.113.10", *preservedTok.AllowIps)

		// 3. Unique constraint on token_id + CRUD + observation + stats.
		devID := "dev_" + string(dialect)
		devName := "Workstation"
		devIP := "203.0.113.10"
		enforce := true
		_, err := model.UpsertNeedTokenTokenBinding(legacyTok.Id, legacyUser.Id, model.NeedTokenTokenBindingPatch{
			BoundDeviceId:   &devID,
			BoundDeviceName: &devName,
			BoundDeviceIp:   &devIP,
			EnforceDeviceIp: &enforce,
		})
		require.NoError(t, err)

		dup := model.NeedTokenTokenBinding{
			TokenId:   legacyTok.Id,
			UserId:    legacyUser.Id,
			CreatedAt: 1700000000,
			UpdatedAt: 1700000000,
		}
		assert.Error(t, db.Create(&dup).Error, "unique index on token_id must reject duplicate binding row")

		nowUnix := time.Now().Unix()
		require.NoError(t, model.RecordTokenRequestObservationSync(legacyTok.Id, legacyUser.Id, "203.0.113.10", "SDK/1.0", false, "", nowUnix-60))
		require.NoError(t, model.RecordTokenRequestObservationSync(legacyTok.Id, legacyUser.Id, "198.51.100.77", "SDK/1.0", true, "device_ip_denied", nowUnix-5))

		stats, err := model.GetNeedTokenUserTokenSecurityStats([]int{legacyUser.Id})
		require.NoError(t, err)
		st := stats[legacyUser.Id]
		assert.Equal(t, 1, st.TokenCount)
		assert.Equal(t, 1, st.DeviceLinkedTokenCount)
		assert.Equal(t, 1, st.WhitelistTokenCount)
		assert.Equal(t, 1, st.IpMismatchTokenCount)
		assert.Equal(t, 1, st.BlockedTokenCount)
	}

	t.Run("sqlite", func(t *testing.T) {
		db, err := gorm.Open(sqlite.Open("file:needtoken_tok_mig_sqlite?mode=memory&cache=shared"), &gorm.Config{})
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
		runDialect(t, db, common.DatabaseTypeSQLite)
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN is not configured")
		}
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = db.Migrator().DropTable(&model.NeedTokenTokenBinding{}, &model.Token{}, &model.User{})
			_ = sqlDB.Close()
		})
		runDialect(t, db, common.DatabaseTypePostgreSQL)
	})

	t.Run("mysql", func(t *testing.T) {
		dsn := os.Getenv("TEST_MYSQL_DSN")
		if dsn == "" {
			t.Skip("TEST_MYSQL_DSN is not configured")
		}
		db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = db.Migrator().DropTable(&model.NeedTokenTokenBinding{}, &model.Token{}, &model.User{})
			_ = sqlDB.Close()
		})
		runDialect(t, db, common.DatabaseTypeMySQL)
	})
}
