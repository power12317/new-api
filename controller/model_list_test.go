package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

type listModelsResponse struct {
	Success bool               `json:"success"`
	Data    []dto.OpenAIModels `json:"data"`
	Object  string             `json:"object"`
}

type userModelsResponse struct {
	Success bool     `json:"success"`
	Data    []string `json:"data"`
}

func setupModelListControllerTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	initModelListColumnNames(t)

	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(&model.ModelReasoningPolicy{}, &model.ModelChannelDisable{}, &model.User{}, &model.Channel{}, &model.Ability{}, &model.Model{}, &model.Vendor{}))

	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})

	return db
}

func initModelListColumnNames(t *testing.T) {
	t.Helper()

	originalIsMasterNode := common.IsMasterNode
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")
	defer func() {
		common.IsMasterNode = originalIsMasterNode
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	}()

	common.IsMasterNode = false
	common.SQLitePath = fmt.Sprintf("file:%s_init?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))

	require.NoError(t, model.InitDB())
	if model.DB != nil {
		sqlDB, err := model.DB.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	}
}

func withTieredBillingConfig(t *testing.T, modes map[string]string, exprs map[string]string) {
	t.Helper()

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		if strings.HasPrefix(key, "billing_setting.") {
			saved[key] = value
		}
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
		model.InvalidatePricingCache()
	})

	modeBytes, err := common.Marshal(modes)
	require.NoError(t, err)
	exprBytes, err := common.Marshal(exprs)
	require.NoError(t, err)

	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": string(modeBytes),
		"billing_setting.billing_expr": string(exprBytes),
	}))
	model.InvalidatePricingCache()
}

func withSelfUseModeDisabled(t *testing.T) {
	t.Helper()

	original := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = false
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = original
	})
}

func withSelfUseModeEnabled(t *testing.T) {
	t.Helper()

	original := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = true
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = original
	})
}

func decodeListModelsPayload(t *testing.T, recorder *httptest.ResponseRecorder) listModelsResponse {
	t.Helper()

	require.Equal(t, http.StatusOK, recorder.Code)
	var payload listModelsResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	require.True(t, payload.Success)
	require.Equal(t, "list", payload.Object)
	return payload
}

func decodeListModelsResponse(t *testing.T, recorder *httptest.ResponseRecorder) map[string]struct{} {
	t.Helper()

	payload := decodeListModelsPayload(t, recorder)
	ids := make(map[string]struct{}, len(payload.Data))
	for _, item := range payload.Data {
		ids[item.Id] = struct{}{}
	}
	return ids
}

func pricingByModelName(pricings []model.Pricing) map[string]model.Pricing {
	byName := make(map[string]model.Pricing, len(pricings))
	for _, pricing := range pricings {
		byName[pricing.ModelName] = pricing
	}
	return byName
}

func modelSquareData[T any](t *testing.T, handler gin.HandlerFunc, path, userGroup string) T {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, path, nil)
	if userGroup != "" {
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, userGroup)
	}
	handler(ctx)
	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool `json:"success"`
		Data    T    `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	return response.Data
}

func TestModelSquareGroupVisibility(t *testing.T) {
	originalGroups := setting.UserUsableGroups2JSONString()
	originalRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalRatios))
	})

	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Public"}`))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"internal":2}`))
			require.NoError(t, db.Create(&[]model.Ability{
				{Model: "shared", Group: "default", ChannelId: 1, Enabled: true},
				{Model: "shared", Group: "internal", ChannelId: 1, Enabled: true},
				{Model: "private-only", Group: "internal", ChannelId: 1, Enabled: true},
				{Model: "wildcard", Group: "all", ChannelId: 1, Enabled: true},
				{Model: "wildcard", Group: "internal", ChannelId: 1, Enabled: true},
			}).Error)
			model.InvalidatePricingCache()
			t.Cleanup(model.InvalidatePricingCache)

			guest := pricingByModelName(modelSquareData[[]model.Pricing](t, GetPricing, "/api/pricing", ""))
			assert.Equal(t, []string{"default"}, guest["shared"].EnableGroup)
			assert.Equal(t, []string{"all"}, guest["wildcard"].EnableGroup)
			assert.NotContains(t, guest, "private-only")
			member := pricingByModelName(modelSquareData[[]model.Pricing](t, GetPricing, "/api/pricing", "internal"))
			assert.ElementsMatch(t, []string{"default", "internal"}, member["shared"].EnableGroup)
			assert.Equal(t, []string{"internal"}, member["private-only"].EnableGroup)

			require.NoError(t, db.AutoMigrate(&model.PerfMetric{}))
			ts := time.Now().Add(-time.Hour).Unix()
			require.NoError(t, db.Create(&[]model.PerfMetric{
				{ModelName: "shared", Group: "default", BucketTs: ts, RequestCount: 1, SuccessCount: 1},
				{ModelName: "shared", Group: "internal", BucketTs: ts, RequestCount: 1},
				{ModelName: "private-only", Group: "internal", BucketTs: ts, RequestCount: 1},
			}).Error)
			const detailPath = "/api/perf-metrics?model=shared"
			const summaryPath = "/api/perf-metrics/summary?recent_model=private-only"
			detail := modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath, "")
			require.Len(t, detail.Groups, 1)
			assert.Equal(t, "default", detail.Groups[0].Group)
			denied := modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath+"&group=internal", "")
			assert.Empty(t, denied.Groups)
			summary := modelSquareData[perfmetrics.SummaryAllResult](t, GetPerfMetricsSummary, summaryPath, "")
			require.Len(t, summary.Models, 1)
			assert.Equal(t, "shared", summary.Models[0].ModelName)
			assert.Equal(t, 100.0, summary.Models[0].SuccessRate)
			assert.NotContains(t, summary.RecentSuccessSeries, "private-only")
			allowed := modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath+"&group=internal", "internal")
			require.Len(t, allowed.Groups, 1)
			assert.Equal(t, "internal", allowed.Groups[0].Group)

			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{}`))
			assert.Empty(t, modelSquareData[[]model.Pricing](t, GetPricing, "/api/pricing", ""))
			assert.Empty(t, modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath, "").Groups)
			assert.Empty(t, modelSquareData[perfmetrics.SummaryAllResult](t, GetPerfMetricsSummary, summaryPath, "").Models)
			dashboard := modelSquareData[perfmetrics.SummaryAllResult](t, GetDashboardPerfMetricsSummary, "/api/data/perf-metrics/summary", "")
			assert.Len(t, dashboard.Models, 2)
			require.NotNil(t, dashboard.Summary)
			assert.Equal(t, 33.33, dashboard.Summary.SuccessRate)
		})
	}
}

func TestModelSquareOrderFollowsSavedSetting(t *testing.T) {
	originalGroups := setting.UserUsableGroups2JSONString()
	originalOrder := *operation_setting.GetModelSquareSetting()
	originalDataExport := common.DataExportEnabled
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalGroups))
		*operation_setting.GetModelSquareSetting() = originalOrder
		common.DataExportEnabled = originalDataExport
	})

	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			// The service caches usage across databases, so usage ordering is
			// covered in the service tests and the query is checked directly below.
			common.DataExportEnabled = false
			*operation_setting.GetModelSquareSetting() = operation_setting.ModelSquareSetting{SortMode: "manual", SortMetric: "tokens", SortDays: 7, SortModels: []string{}}
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Public"}`))
			vendor := model.Vendor{Name: "Acme", Icon: "Acme.Color"}
			require.NoError(t, db.Create(&vendor).Error)
			require.NoError(t, db.Create(&model.Model{ModelName: "vip-only", Icon: "Vip.Color", VendorID: vendor.Id, Status: 1}).Error)
			require.NoError(t, db.Create(&[]model.Ability{
				{Model: "alpha", Group: "default", ChannelId: 1, Enabled: true},
				{Model: "gamma", Group: "default", ChannelId: 1, Enabled: true},
				{Model: "vip-only", Group: "vip", ChannelId: 1, Enabled: true},
			}).Error)
			model.InvalidatePricingCache()
			t.Cleanup(model.InvalidatePricingCache)

			manual := []string{"gamma", "alpha"}
			for _, step := range []struct {
				key, value string
				rejected   bool
				want       []string
			}{
				{want: []string{}},
				{key: "model_square_setting.sort_models", value: `["gamma","vip-only","alpha","gamma"]`, want: manual},
				{key: "model_square_setting.sort_mode", value: "random", rejected: true, want: manual},
				{key: "model_square_setting.sort_metric", value: "cost", rejected: true, want: manual},
				{key: "model_square_setting.sort_days", value: "3", rejected: true, want: manual},
				{key: "model_square_setting.sort_models", value: `"gamma"`, rejected: true, want: manual},
			} {
				if step.key != "" {
					err := model.UpdateOption(step.key, step.value)
					if step.rejected {
						require.Error(t, err, step.key)
					} else {
						require.NoError(t, err, step.key)
					}
				}
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/api/pricing", nil)
				GetPricing(ctx)
				require.Equal(t, http.StatusOK, recorder.Code)
				var response struct {
					ModelOrder map[string][]string `json:"model_order"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				assert.Equal(t, map[string][]string{"recommended": step.want, "requests": {}, "tokens": {}}, response.ModelOrder, step.key)
			}

			// The admin preview offers the models of every group.
			assert.ElementsMatch(t, []modelSquareUsage{
				{ModelName: "alpha"},
				{ModelName: "gamma"},
				{ModelName: "vip-only", Icon: "Vip.Color", VendorName: "Acme", VendorIcon: "Acme.Color"},
			}, modelSquareData[[]modelSquareUsage](t, GetModelSquareUsage, "/api/models/square_usage?days=7", ""))

			require.NoError(t, db.AutoMigrate(&model.QuotaData{}))
			now := time.Now().Unix()
			require.NoError(t, db.Create(&[]model.QuotaData{
				{UserID: 1, Username: "a", ModelName: "alpha", CreatedAt: now - 3600, Count: 3, TokenUsed: 100},
				{UserID: 2, Username: "b", ModelName: "alpha", CreatedAt: now - 7200, Count: 2},
				{UserID: 1, Username: "a", ModelName: "vip-only", CreatedAt: now - 3600, Count: 1},
				{UserID: 1, Username: "a", ModelName: "gamma", CreatedAt: now - 8*24*3600, Count: 9, TokenUsed: 900},
				{UserID: 1, Username: "a", ModelName: "", CreatedAt: now - 3600, Count: 4, TokenUsed: 40},
			}).Error)
			totals, err := model.GetModelUsageTotals(now-7*24*3600, now)
			require.NoError(t, err)
			assert.ElementsMatch(t, []model.ModelUsageTotal{
				{ModelName: "alpha", Requests: 5, Tokens: 100},
				{ModelName: "vip-only", Requests: 1},
			}, totals)
		})
	}
}

func decodeUserModelsResponse(t *testing.T, recorder *httptest.ResponseRecorder) []string {
	t.Helper()

	require.Equal(t, http.StatusOK, recorder.Code)
	var payload userModelsResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	require.True(t, payload.Success)
	return payload.Data
}

func TestGetUserModelsFiltersByRequestedGroup(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1002,
		Username: "playground-model-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-default-only-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-disabled-model", ChannelId: 1, Enabled: false},
	}).Error)

	defaultRecorder := httptest.NewRecorder()
	defaultContext, _ := gin.CreateTestContext(defaultRecorder)
	defaultContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=default", nil)
	defaultContext.Set("id", 1002)

	GetUserModels(defaultContext)

	defaultModels := decodeUserModelsResponse(t, defaultRecorder)
	require.ElementsMatch(t, []string{"zz-default-only-model"}, defaultModels)

	vipRecorder := httptest.NewRecorder()
	vipContext, _ := gin.CreateTestContext(vipRecorder)
	vipContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=vip", nil)
	vipContext.Set("id", 1002)

	GetUserModels(vipContext)

	require.Empty(t, decodeUserModelsResponse(t, vipRecorder))
}

func TestGetUserModelsExpandsAutoGroupsInConfiguredOrder(t *testing.T) {
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalSpecialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.ReadAll()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		specialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
		specialGroups.Clear()
		specialGroups.AddAll(originalSpecialGroups)
	})

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["vip","default","unavailable"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"auto":"自动分组","default":"默认分组","unavailable":"不可用分组"}`))
	specialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
	specialGroups.Clear()
	specialGroups.Set("default", map[string]string{
		"+:vip":         "VIP 分组",
		"-:unavailable": "",
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1003,
		Username: "playground-auto-model-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "vip", Model: "zz-vip-model", ChannelId: 1, Enabled: true},
		{Group: "vip", Model: "zz-shared-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-default-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-shared-model", ChannelId: 2, Enabled: true},
		{Group: "unavailable", Model: "zz-unavailable-model", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=auto", nil)
	context.Set("id", 1003)

	GetUserModels(context)

	models := decodeUserModelsResponse(t, recorder)
	require.Len(t, models, 3)
	assert.ElementsMatch(t, []string{"zz-vip-model", "zz-shared-model"}, models[:2])
	assert.Equal(t, "zz-default-model", models[2])
}

func TestListModelsIncludesTieredBillingModel(t *testing.T) {
	withSelfUseModeDisabled(t)
	withTieredBillingConfig(t, map[string]string{
		"zz-tiered-visible-model":      "tiered_expr",
		"zz-tiered-empty-expr-model":   "tiered_expr",
		"zz-tiered-missing-expr-model": "tiered_expr",
	}, map[string]string{
		"zz-tiered-visible-model":    `tier("base", p * 1 + c * 2)`,
		"zz-tiered-empty-expr-model": "   ",
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1001,
		Username: "model-list-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-tiered-visible-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-tiered-empty-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-tiered-missing-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-unpriced-model", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ctx.Set("id", 1001)

	ListModels(ctx, constant.ChannelTypeOpenAI)

	ids := decodeListModelsResponse(t, recorder)
	require.Contains(t, ids, "zz-tiered-visible-model")
	require.NotContains(t, ids, "zz-tiered-empty-expr-model")
	require.NotContains(t, ids, "zz-tiered-missing-expr-model")
	require.NotContains(t, ids, "zz-unpriced-model")

	pricingByName := pricingByModelName(model.GetPricing())
	visiblePricing, ok := pricingByName["zz-tiered-visible-model"]
	require.True(t, ok)
	require.Equal(t, "tiered_expr", visiblePricing.BillingMode)
	require.NotEmpty(t, visiblePricing.BillingExpr)

	emptyExprPricing, ok := pricingByName["zz-tiered-empty-expr-model"]
	require.True(t, ok)
	require.Empty(t, emptyExprPricing.BillingMode)
	require.Empty(t, emptyExprPricing.BillingExpr)

	missingExprPricing, ok := pricingByName["zz-tiered-missing-expr-model"]
	require.True(t, ok)
	require.Empty(t, missingExprPricing.BillingMode)
	require.Empty(t, missingExprPricing.BillingExpr)
}

func TestListModelsUsesAdvancedCustomEndpointTypesFromPricingCache(t *testing.T) {
	withSelfUseModeEnabled(t)
	db := setupModelListControllerTestDB(t)

	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() {
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		model.InvalidatePricingCache()
	})

	require.NoError(t, db.Create(&model.User{
		Id:       1003,
		Username: "advanced-custom-model-list-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)

	channel := &model.Channel{
		Id:     701,
		Type:   constant.ChannelTypeAdvancedCustom,
		Key:    "advanced-custom-key",
		Status: common.ChannelStatusEnabled,
		Name:   "advanced-custom-channel",
		Group:  "default",
		Models: "gemini-3.5-flash",
	}
	channel.SetOtherSettings(dto.ChannelOtherSettings{
		AdvancedCustom: &dto.AdvancedCustomConfig{
			Routes: []dto.AdvancedCustomRoute{
				{
					IncomingPath: "/v1/chat/completions",
					UpstreamPath: "/v1/chat/completions",
				},
				{
					IncomingPath: "/v1/responses",
					UpstreamPath: "/v1beta/models/{model}:generateContent",
					Converter:    "openai_responses_to_gemini_generate_content",
					Models:       []string{"re:^gemini-"},
				},
			},
		},
	})
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     "default",
		Model:     "gemini-3.5-flash",
		ChannelId: 701,
		Enabled:   true,
	}).Error)

	model.InitChannelCache()
	model.GetPricing()

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ctx.Set("id", 1003)

	ListModels(ctx, constant.ChannelTypeOpenAI)

	payload := decodeListModelsPayload(t, recorder)
	require.Len(t, payload.Data, 1)
	require.Equal(t, "gemini-3.5-flash", payload.Data[0].Id)
	require.Equal(t, []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
	}, payload.Data[0].SupportedEndpointTypes)
}

func TestListModelsTokenLimitIncludesTieredBillingModel(t *testing.T) {
	withSelfUseModeDisabled(t)
	withTieredBillingConfig(t, map[string]string{
		"zz-token-tiered-visible-model":      "tiered_expr",
		"zz-token-tiered-empty-expr-model":   "tiered_expr",
		"zz-token-tiered-missing-expr-model": "tiered_expr",
	}, map[string]string{
		"zz-token-tiered-visible-model":    `tier("base", p * 1 + c * 2)`,
		"zz-token-tiered-empty-expr-model": "",
	})
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-token-tiered-visible-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-token-tiered-empty-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-token-tiered-missing-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-token-unpriced-model", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimit, map[string]bool{
		"zz-token-tiered-visible-model":      true,
		"zz-token-tiered-empty-expr-model":   true,
		"zz-token-tiered-missing-expr-model": true,
		"zz-token-unpriced-model":            true,
	})

	ListModels(ctx, constant.ChannelTypeOpenAI)

	ids := decodeListModelsResponse(t, recorder)
	require.Contains(t, ids, "zz-token-tiered-visible-model")
	require.NotContains(t, ids, "zz-token-tiered-empty-expr-model")
	require.NotContains(t, ids, "zz-token-tiered-missing-expr-model")
	require.NotContains(t, ids, "zz-token-unpriced-model")
}

func TestListModelsTokenLimitUsesResolvedCustomAutoGroups(t *testing.T) {
	withSelfUseModeEnabled(t)
	originalMax := setting.GetMaxTokenAutoGroups()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalRatios := ratio_setting.GroupRatio2JSONString()
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("5"))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", originalMax)))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalRatios))
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "vip", Model: "zz-vip-allowed", ChannelId: 1, Enabled: true},
		{Group: "vip", Model: "zz-vip-denied", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-default-outside-snapshot", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenGroup, "auto")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"vip"})
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimit, map[string]bool{
		"zz-vip-allowed":              true,
		"zz-default-outside-snapshot": true,
		"zz-not-enabled":              true,
	})

	ListModels(ctx, constant.ChannelTypeOpenAI)
	ids := decodeListModelsResponse(t, recorder)
	require.Equal(t, map[string]struct{}{"zz-vip-allowed": {}}, ids)

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	emptyRecorder := httptest.NewRecorder()
	emptyCtx, _ := gin.CreateTestContext(emptyRecorder)
	emptyCtx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(emptyCtx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenGroup, "auto")
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenAutoGroups, []string{"vip"})
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenModelLimit, map[string]bool{"zz-vip-allowed": true})

	require.NotPanics(t, func() {
		ListModels(emptyCtx, constant.ChannelTypeAnthropic)
	})
	var anthropicResponse struct {
		Data    []dto.AnthropicModel `json:"data"`
		FirstID string               `json:"first_id"`
		LastID  string               `json:"last_id"`
	}
	require.NoError(t, common.Unmarshal(emptyRecorder.Body.Bytes(), &anthropicResponse))
	require.Empty(t, anthropicResponse.Data)
	require.Empty(t, anthropicResponse.FirstID)
	require.Empty(t, anthropicResponse.LastID)
}

func TestSetupLoginDoesNotTouchPasswordWhenPasswordFieldOmitted(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}, &model.UserSession{}, &model.TwoFA{}, &model.PasskeyCredential{}))

	hashedPassword, err := common.Password2Hash("CurrentPassword123")
	require.NoError(t, err)
	user := &model.User{
		Username: "twofa-user",
		Password: hashedPassword,
		Role:     common.RoleCommonUser,
		Status:   common.UserStatusEnabled,
		Group:    "default",
	}
	require.NoError(t, db.Create(user).Error)

	router := gin.New()
	router.GET("/", func(c *gin.Context) {
		setupLogin(&model.User{
			Id:          user.Id,
			AuthVersion: user.AuthVersion,
			Username:    user.Username,
			Role:        user.Role,
			Status:      user.Status,
			Group:       user.Group,
		}, nil, c)
	})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	var stored model.User
	require.NoError(t, db.First(&stored, user.Id).Error)
	assert.Equal(t, hashedPassword, stored.Password)
}

func TestCodexCatalogRoutes(t *testing.T) {
	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			withSelfUseModeEnabled(t)
			var hits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				assert.Empty(t, r.Header.Get("Cookie"))
				assert.Empty(t, r.Header.Get("X-Client-Only"))
				if r.URL.Path == "/public" {
					assert.Empty(t, r.Header.Get("Authorization"))
					assert.Empty(t, r.Header.Get("X-Provider"))
					assert.Empty(t, r.URL.RawQuery)
					fmt.Fprint(w, `{"models":[{"slug":"gpt-6.3-astra","display_name":"Official","input_modalities":["text","audio"],"default_reasoning_level":"persistent","supported_reasoning_levels":[{"effort":"persistent"}],"node_repl_auto_review_required":true,"model_messages":{"instructions_template":"official","persistent_instructions":"persist","persistent_turn_budget":{"instructions":"work","deadline_template":"deadline","budget_seconds":100}}},{"slug":"public-only"}]}`)
					return
				}
				assert.Equal(t, "client_version=0.177.3", r.URL.RawQuery)
				switch r.Header.Get("Authorization") {
				case "Bearer first":
					assert.Equal(t, "local", r.Header.Get("X-Provider"))
					fmt.Fprint(w, `{"models":[{"slug":"shared","default_reasoning_level":"missing","input_modalities":["image","bogus"],"supported_reasoning_levels":[{"effort":"high"}],"experimental_supported_tools":["a"],"additional_speed_tiers":["fast"],"service_tiers":[{"id":"priority","name":"Fast"}],"context_window":1024},{"slug":"shared","supported_reasoning_levels":[{"effort":"high"},{"effort":"medium"}],"supports_search_tool":true},{"slug":"blocked","experimental_supported_tools":["wrong-channel"]},{"slug":"gpt-6.3-astra","input_modalities":["text"],"node_repl_auto_review_required":false,"base_instructions":"unsafe","supported_reasoning_levels":[{"effort":"low"}]},{"slug":"alias","experimental_supported_tools":["raw-only"]},null,1]}`)
				case "Bearer second":
					assert.Equal(t, "/backend-api/codex/models", r.URL.Path)
					assert.Equal(t, "test-account", r.Header.Get("ChatGPT-Account-Id"))
					fmt.Fprint(w, `{"models":[{"slug":"shared","input_modalities":["text","audio"],"default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"}],"experimental_supported_tools":["a","b"],"additional_speed_tiers":["other"],"service_tiers":[{"id":"priority"},{"id":"standard"}],"supports_search_tool":false,"context_window":2048,"shell_type":"invalid","truncation_policy":{"mode":"bad"}},{"slug":"blocked","experimental_supported_tools":["allowed"]},{"slug":"plain","experimental_supported_tools":["unavailable-here"]}],"data":[
						{"id":"shared","service_tiers":[{"id":"data-speed"}]},
						{"id":"shared","experimental_supported_tools":["data-tool"]},
						{"id":"shared","context_window":4096},
						{"id":"plain","supports_search_tool":true},
						{"id":"blocked","object":"model","owned_by":"untrusted"},
						{"id":"outside","input_modalities":["audio"]}]}`)
				case "Bearer fail":
					http.Error(w, "unavailable", 503)
				default:
					t.Error("unexpected source or client authentication")
				}
			}))
			defer upstream.Close()
			saved := codexCatalogs
			codexCatalogs = &codexCatalogCache{officialURL: upstream.URL + "/public", slots: make(chan struct{}, 4)}
			defer func() { codexCatalogs = saved }()
			for i, channel := range []model.Channel{
				{Key: "off\nfirst", Models: "shared,alias,blocked,denied", Priority: common.GetPointer(int64(90)), ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeyMode: constant.MultiKeyModePolling, MultiKeyStatusList: map[int]int{0: common.ChannelStatusManuallyDisabled}}, HeaderOverride: common.GetPointer(`{"*":true,"X-Provider":"local"}`), ModelMapping: common.GetPointer(`{"alias":"middle","middle":"gpt-6.3-astra"}`)},
				{Key: `{"access_token":"second","account_id":"test-account"}`, Type: constant.ChannelTypeCodex, Models: "shared,blocked"},
				{Key: "fail", Models: "shared,plain"},
				{Key: "not-authorized", Models: "shared,other-group", Group: "private"},
				{Key: "not-authorized", Models: "shared,off", Status: common.ChannelStatusManuallyDisabled},
				{Key: "not-authorized", Models: "shared,disabled"},
			} {
				if channel.Group == "" {
					channel.Group = "default"
				}
				if channel.Type == 0 {
					channel.Type = constant.ChannelTypeOpenAI
				}
				channel.BaseURL = &upstream.URL
				channel.Id = i + 1
				require.NoError(t, channel.Insert())
			}
			for _, p := range []struct {
				id   int
				name string
			}{{1, "blocked"}, {6, "shared"}, {6, "disabled"}} {
				require.NoError(t, model.SetModelChannelDisabled(t.Context(), p.id, p.name, true))
			}
			invoke := func(path string, kind int, allowed ...string) gjson.Result {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodGet, path, nil)
				c.Request.Header.Set("Cookie", "client-only")
				c.Request.Header.Set("Authorization", "Bearer user-token")
				c.Request.Header.Set("X-Client-Only", "private")
				common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
				if allowed != nil {
					limits := map[string]bool{}
					for _, name := range allowed {
						limits[name] = true
					}
					common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
					common.SetContextKey(c, constant.ContextKeyTokenModelLimit, limits)
				}
				ListModels(c, kind)
				require.Equal(t, http.StatusOK, recorder.Code)
				return gjson.Parse(recorder.Body.String())
			}
			const path = "/v1/models?client_version=0.177.3"
			for _, url := range []string{"/v1/models", "/v1/models?client_version=invalid", path + "&client_version=0.1.2", "/v1beta/openai/models?client_version=0.177.3"} {
				assert.False(t, invoke(url, constant.ChannelTypeOpenAI).Get("models").Exists())
			}
			assert.True(t, invoke(path, constant.ChannelTypeAnthropic).Get("first_id").Exists())
			assert.True(t, invoke(path, constant.ChannelTypeGemini).Get("models.0.name").Exists())
			assert.Zero(t, hits.Load())
			payload := invoke(path, constant.ChannelTypeOpenAI, "shared", "alias", "blocked", "plain", "disabled", "off", "other-group")
			require.JSONEq(t, `["alias","blocked","plain","shared"]`, payload.Get("models.#.slug").Raw, payload.Raw)
			assert.Equal(t, payload.Get("models.#.slug").Raw, payload.Get("data.#.id").Raw)
			assert.NotContains(t, payload.Raw, "unsafe")
			assert.NotContains(t, payload.Raw, "wrong-channel")
			assert.NotContains(t, payload.Raw, "unavailable-here")
			assert.JSONEq(t, `["allowed"]`, payload.Get("models.1.experimental_supported_tools").Raw)
			assert.JSONEq(t, `["text"]`, payload.Get("models.2.input_modalities").Raw)
			alias := payload.Get("models.0")
			assert.JSONEq(t, `["persistent","low"]`, alias.Get("supported_reasoning_levels.#.effort").Raw)
			assert.Equal(t, "persistent", alias.Get("default_reasoning_level").Str)
			assert.True(t, alias.Get("node_repl_auto_review_required").Bool())
			assert.Equal(t, "persist", alias.Get("model_messages.persistent_instructions").Str)
			assert.EqualValues(t, 100, alias.Get("model_messages.persistent_turn_budget.budget_seconds").Int())
			shared := payload.Get("models.3")
			assert.JSONEq(t, `["image","text","audio"]`, shared.Get("input_modalities").Raw)
			assert.JSONEq(t, `["high","medium","low"]`, shared.Get("supported_reasoning_levels.#.effort").Raw)
			assert.Equal(t, "low", shared.Get("default_reasoning_level").Str)
			require.NoError(t, model.SetReasoningEffort(t.Context(), "shared", "low", false, []string{"low", "medium", "high"}, 1))
			limited := invoke(path, constant.ChannelTypeOpenAI, "shared").Get("models.0")
			assert.JSONEq(t, `["high","medium"]`, limited.Get("supported_reasoning_levels.#.effort").Raw)
			assert.Equal(t, "medium", limited.Get("default_reasoning_level").Str)
			require.NoError(t, model.SetReasoningEffort(t.Context(), "shared", "low", true, nil, 1))
			restored := invoke(path, constant.ChannelTypeOpenAI, "shared").Get("models.0")
			assert.JSONEq(t, shared.Get("supported_reasoning_levels").Raw, restored.Get("supported_reasoning_levels").Raw)
			assert.Equal(t, "low", restored.Get("default_reasoning_level").Str)
			assert.JSONEq(t, `["a","b","data-tool"]`, shared.Get("experimental_supported_tools").Raw)
			assert.JSONEq(t, `["fast","other"]`, shared.Get("additional_speed_tiers").Raw)
			assert.JSONEq(t, `["priority","standard","data-speed"]`, shared.Get("service_tiers.#.id").Raw)
			assert.True(t, shared.Get("supports_search_tool").Bool())
			assert.False(t, payload.Get("models.2.supports_search_tool").Bool())
			assert.EqualValues(t, 4096, shared.Get("context_window").Int())
			assert.Equal(t, "disabled", shared.Get("shell_type").Str)
			assert.Equal(t, "tokens", shared.Get("truncation_policy.mode").Str)
			assert.JSONEq(t, `["plain"]`, invoke(path, constant.ChannelTypeOpenAI, "plain").Get("models.#.slug").Raw)
			global := model_setting.GetGlobalSettings()
			old := global.PassThroughRequestEnabled
			defer func() { global.PassThroughRequestEnabled = old }()
			global.PassThroughRequestEnabled = true
			raw := invoke(path, constant.ChannelTypeOpenAI, "alias")
			assert.JSONEq(t, `["raw-only"]`, raw.Get("models.0.experimental_supported_tools").Raw)
			assert.NotContains(t, raw.Raw, "persistent")
			global.PassThroughRequestEnabled = false
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 1).Update("setting", `{"pass_through_body_enabled":true}`).Error)
			assert.JSONEq(t, raw.Raw, invoke(path, constant.ChannelTypeOpenAI, "alias").Raw)
			assert.EqualValues(t, 5, hits.Load())
			stored, err := model.GetChannelById(1, true)
			require.NoError(t, err)
			assert.Zero(t, stored.ChannelInfo.MultiKeyPollingIndex)
			withSelfUseModeDisabled(t)
			assert.JSONEq(t, `[]`, invoke(path, constant.ChannelTypeOpenAI, "plain").Get("models").Raw)
		})
	}
}

func TestCodexCatalogBoundedDiscovery(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/40":
			fmt.Fprint(w, `{"models":[{"slug":"shared","input_modalities":["audio"]}]}`)
		case "/39":
			fmt.Fprint(w, `{"models":"malformed","data":[{"id":"shared","input_modalities":["image"]}]}`)
		case "/2":
			http.Redirect(w, r, "/disallowed", http.StatusTemporaryRedirect)
		case "/disallowed":
			t.Error("followed redirect")
		case "/3":
			fmt.Fprint(w, `{"models":[`)
		default:
			fmt.Fprint(w, `{"models":[{"slug":"shared"}]}`)
		}
	}))
	defer server.Close()
	cache := &codexCatalogCache{officialURL: server.URL + "/official", slots: make(chan struct{}, 4)}
	var sources []codexSource
	for i := 1; i <= 40; i++ {
		r, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/%d", server.URL, i), nil)
		require.NoError(t, err)
		sources = append(sources, codexSource{channel: &model.Channel{Id: i}, request: r})
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			indexes := cache.load(t.Context(), sources, false)
			assert.Empty(t, indexes[2])
			assert.Empty(t, indexes[3])
			assert.Equal(t, []codexMetadata{{"id": "shared", "input_modalities": []any{"image"}}}, indexes[39]["shared"])
			assert.Equal(t, []codexMetadata{{"slug": "shared", "input_modalities": []any{"audio"}}}, indexes[40]["shared"])
		})
	}
	wg.Wait()
	assert.EqualValues(t, 41, calls.Load())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.NotEmpty(t, cache.load(ctx, sources, false)[40])
}

func TestCodexCatalogCompactAliases(t *testing.T) {
	const name = "gpt-6.3-astra"
	entry := mergeCodexModel(name, offlineCodex[name], nil)
	assert.Contains(t, entry["input_modalities"], "audio")
	assert.True(t, slices.ContainsFunc(entry["supported_reasoning_levels"].([]map[string]string), func(item map[string]string) bool { return item["effort"] == "persistent" }))
	assert.Equal(t, true, entry["node_repl_auto_review_required"])
	template := strings.Repeat("a", 100000)
	rows := []codexMetadata{{"model_messages": map[string]any{"instructions_template": template}}}
	var models []codexMetadata
	for i := range 50 {
		models = append(models, mergeCodexModel(fmt.Sprintf("alias-%d", i), rows, nil))
	}
	body, err := encodeCodexCatalog(models, nil)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(body), 1<<20)
	assert.Len(t, gjson.GetBytes(body, "models").Array(), 50)
	assert.Equal(t, template, gjson.GetBytes(body, "models.0.model_messages.instructions_template").Str)
	assert.True(t, gjson.GetBytes(body, "models.49.base_instructions").Exists())

	// When the compatibility data array alone pushes the response over
	// the discovery limit, every authorized slug still has to survive.
	models = nil
	var data []dto.OpenAIModels
	for i := range 2500 {
		id := fmt.Sprintf("plain-model-%04d", i)
		models = append(models, mergeCodexModel(id, nil, nil))
		data = append(data, dto.OpenAIModels{Id: id, Object: "model", OwnedBy: "local"})
	}
	body, err = encodeCodexCatalog(models, data)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(body), 1<<20)
	assert.EqualValues(t, 2500, gjson.GetBytes(body, "models.#").Int())
	assert.False(t, gjson.GetBytes(body, "data").Exists())
}

func TestCodexCatalogNestedGateway(t *testing.T) {
	cache := &codexCatalogCache{slots: make(chan struct{}, 2)}
	var sources []codexSource
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/public" {
			fmt.Fprint(w, `{"models":[]}`)
			return
		}
		calls.Add(1)
		assert.Equal(t, catalogVia, r.Header.Get("Via"))
		nested := cache.load(r.Context(), sources, true)
		assert.Empty(t, nested[1])
		fmt.Fprint(w, `{"models":[{"slug":"nested","input_modalities":["audio"]}]}`)
	}))
	defer server.Close()
	cache.officialURL = server.URL + "/public"
	src := codexSource{channel: &model.Channel{Id: 1, Type: constant.ChannelTypeNewAPI, Key: "local", BaseURL: &server.URL}}
	src.request = src.modelRequest("0.177.3")
	sources = []codexSource{src}
	index := cache.load(t.Context(), sources, false)
	assert.NotEmpty(t, index[1]["nested"])
	assert.EqualValues(t, 1, calls.Load())
}

func TestCodexCatalogAutoGroups(t *testing.T) {
	setupModelListControllerTestDB(t)
	withSelfUseModeEnabled(t)
	oldGroups, oldRatios := setting.UserUsableGroups2JSONString(), ratio_setting.GroupRatio2JSONString()
	defer func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(oldGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldRatios))
	}()
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default","vip":"vip"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))
	saved := codexCatalogs
	defer func() { codexCatalogs = saved }()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer vip":
			fmt.Fprint(w, `{"models":[{"slug":"shared","input_modalities":["audio"]}]}`)
		case "Bearer default":
			fmt.Fprint(w, `{"models":[{"slug":"shared","input_modalities":["image"]}]}`)
		default:
			fmt.Fprint(w, `{"models":[]}`)
		}
	}))
	defer upstream.Close()
	codexCatalogs = &codexCatalogCache{officialURL: upstream.URL, slots: make(chan struct{}, 2)}
	for _, group := range []string{"default", "vip"} {
		ch := model.Channel{Key: group, Group: group, Models: "shared," + group, Type: constant.ChannelTypeOpenAI, BaseURL: &upstream.URL}
		require.NoError(t, ch.Insert())
	}
	invoke := func(groups []string) gjson.Result {
		r := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(r)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.177.3", nil)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyTokenGroup, "auto")
		common.SetContextKey(c, constant.ContextKeyTokenAutoGroups, groups)
		ListModels(c, constant.ChannelTypeOpenAI)
		require.Equal(t, http.StatusOK, r.Code)
		return gjson.GetBytes(r.Body.Bytes(), "models")
	}
	both := invoke([]string{"default", "vip"})
	assert.JSONEq(t, `["default","shared","vip"]`, both.Get("#.slug").Raw)
	assert.JSONEq(t, `["image","audio"]`, both.Get("1.input_modalities").Raw)
	vip := invoke([]string{"vip"})
	assert.JSONEq(t, `["shared","vip"]`, vip.Get("#.slug").Raw)
	assert.JSONEq(t, `["audio"]`, vip.Get("0.input_modalities").Raw)
	require.NoError(t, model.SetModelChannelDisabled(t.Context(), 2, "shared", true))
	assert.JSONEq(t, `["vip"]`, invoke([]string{"vip"}).Get("#.slug").Raw)
	assert.JSONEq(t, `[]`, invoke([]string{}).Raw)
}
