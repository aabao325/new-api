package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestBuildRankingsSnapshotScalesUsage(t *testing.T) {
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.QuotaData{}, &model.Channel{}, &model.Ability{}, &model.Model{}, &model.Vendor{}))
	previousDB := model.DB
	model.DB = database
	model.InvalidatePricingCache()
	t.Cleanup(func() {
		model.DB = previousDB
		model.InvalidatePricingCache()
		_ = sqlDB.Close()
	})

	now := time.Now()
	require.NoError(t, database.Create(&[]model.QuotaData{
		// Current week.
		{ModelName: "alpha", CreatedAt: now.Add(-time.Hour).Unix(), Count: 2, TokenUsed: 1000},
		{ModelName: "beta", CreatedAt: now.Add(-time.Hour).Unix(), Count: 8, TokenUsed: 3000},
		// Previous week.
		{ModelName: "alpha", CreatedAt: now.Add(-8 * 24 * time.Hour).Unix(), Count: 1, TokenUsed: 500},
		{ModelName: "beta", CreatedAt: now.Add(-8 * 24 * time.Hour).Unix(), Count: 1, TokenUsed: 3000},
	}).Error)

	snapshot, err := buildRankingsSnapshot(rankingPeriodConfig{
		id: "week", duration: 7 * 24 * time.Hour, bucketSize: 24 * 3600, labelLayout: "Jan 2", hasPrevious: true,
	}, now)
	require.NoError(t, err)

	require.Len(t, snapshot.Models, 2)
	alpha := snapshot.Models[1]
	assert.Equal(t, "alpha", alpha.ModelName)
	// Stored 1000 tokens are displayed as 100000, but the ratio is unchanged.
	assert.Equal(t, int64(100_000), alpha.TotalTokens)
	assert.Equal(t, 0.25, alpha.Share)
	assert.Equal(t, 100.0, alpha.GrowthPct)
	assert.Equal(t, int64(400_000), sumRankedTokens(snapshot.Models))
}

func sumRankedTokens(rows []RankedModel) int64 {
	total := int64(0)
	for _, row := range rows {
		total += row.TotalTokens
	}
	return total
}
