package relay

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCoverMidjourneyTaskDtoReturnsImageUrls(t *testing.T) {
	tests := []struct {
		name   string
		stored string
		want   []dto.ImgUrls
	}{
		{
			name:   "multiple urls",
			stored: `[{"url":"https://cdn.example.com/0.png"},{"url":"https://cdn.example.com/1.png"}]`,
			want:   []dto.ImgUrls{{Url: "https://cdn.example.com/0.png"}, {Url: "https://cdn.example.com/1.png"}},
		},
		{name: "task without image urls", stored: ""},
		{name: "upstream null", stored: "null"},
		{name: "invalid stored json", stored: "not-json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := coverMidjourneyTaskDto(nil, &model.Midjourney{MjId: "1740023069745848", ImageUrls: tt.stored})
			assert.Equal(t, tt.want, task.ImageUrls)
		})
	}
}

func TestCoverMidjourneyTaskDtoSerializesImageUrlsField(t *testing.T) {
	task := coverMidjourneyTaskDto(nil, &model.Midjourney{
		MjId:      "1740023069745848",
		ImageUrls: `[{"url":"https://cdn.example.com/0.png"}]`,
	})
	body, err := common.Marshal(task)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"imageUrls":[{"url":"https://cdn.example.com/0.png"}]`)
}
