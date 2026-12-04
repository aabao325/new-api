package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/stretchr/testify/require"
)

func TestFetchMidjourneyTaskReadsSingleTaskEndpoint(t *testing.T) {
	service.InitHttpClient()
	var gotPath, gotSecret string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotSecret = r.Header.Get("mj-api-secret")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1796370450924471","status":"SUCCESS","imageUrls":[{"url":"https://cdn.example.com/0.png"},{"url":"https://cdn.example.com/1.png"}]}`))
	}))
	defer server.Close()

	baseURL := server.URL
	channel := &model.Channel{Id: 1, BaseURL: &baseURL, Key: "mj-secret"}

	task, err := fetchMidjourneyTask(context.Background(), channel, "1796370450924471")
	require.NoError(t, err)
	require.Equal(t, "/mj/task/1796370450924471/fetch", gotPath)
	require.Equal(t, "mj-secret", gotSecret)
	require.Equal(t, []dto.ImgUrls{
		{Url: "https://cdn.example.com/0.png"},
		{Url: "https://cdn.example.com/1.png"},
	}, task.ImageUrls)
}
