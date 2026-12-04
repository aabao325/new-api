package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
)

// midjourneyPollSummary is the result recorded on a midjourney_poll system task
// row, summarizing one polling pass.
type midjourneyPollSummary struct {
	UnfinishedTasks int `json:"unfinished_tasks"`
	ChannelsScanned int `json:"channels_scanned"`
	NullTasksFailed int `json:"null_tasks_failed"`
}

// runMidjourneyTaskUpdateOnce performs one Midjourney polling pass synchronously.
// It honors ctx cancellation (the system-task runner cancels it when the lease
// is lost) and, when report is non-nil, reports progress as (processedChannels,
// totalChannels) so the system task surfaces a percentage.
func runMidjourneyTaskUpdateOnce(ctx context.Context, report func(processed, total int)) midjourneyPollSummary {
	summary := midjourneyPollSummary{}
	if ctx == nil {
		ctx = context.Background()
	}

	tasks := model.GetAllUnFinishTasks()
	if len(tasks) == 0 {
		return summary
	}
	summary.UnfinishedTasks = len(tasks)

	logger.LogInfo(ctx, common.LogText("unfinished tasks found: %v", len(tasks)))
	taskChannelM := make(map[int][]string)
	taskM := make(map[string]*model.Midjourney)
	nullTaskIds := make([]int, 0)
	for _, task := range tasks {
		if task.MjId == "" {
			// 统计失败的未完成任务
			nullTaskIds = append(nullTaskIds, task.Id)
			continue
		}
		taskM[task.MjId] = task
		taskChannelM[task.ChannelId] = append(taskChannelM[task.ChannelId], task.MjId)
	}
	if len(nullTaskIds) > 0 {
		summary.NullTasksFailed = len(nullTaskIds)
		err := model.MjBulkUpdateByTaskIds(nullTaskIds, map[string]any{
			"status":   "FAILURE",
			"progress": "100%",
		})
		if err != nil {
			logger.LogError(ctx, common.LogText("Fix null mj_id task error: %v", err))
		} else {
			logger.LogInfo(ctx, common.LogText("Fix null mj_id task success: %v", nullTaskIds))
		}
	}
	if len(taskChannelM) == 0 {
		return summary
	}

	totalChannels := len(taskChannelM)
	processedChannels := 0
	for channelId, taskIds := range taskChannelM {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if report != nil {
			report(processedChannels, totalChannels)
		}
		processedChannels++
		summary.ChannelsScanned++
		logger.LogInfo(ctx, common.LogText("channel #%d has %d unfinished tasks", channelId, len(taskIds)))
		if len(taskIds) == 0 {
			continue
		}
		midjourneyChannel, err := model.CacheGetChannel(channelId)
		if err != nil {
			logger.LogError(ctx, common.LogText("CacheGetChannel: %v", err))
			err := model.MjBulkUpdate(taskIds, map[string]any{
				"fail_reason": "Failed to get the channel information. Please contact the administrator",
				"status":      "FAILURE",
				"progress":    "100%",
			})
			if err != nil {
				logger.LogInfo(ctx, common.LogText("UpdateMidjourneyTask error: %v", err))
			}
			continue
		}
		requestUrl := fmt.Sprintf("%s/mj/task/list-by-condition", *midjourneyChannel.BaseURL)

		body, err := common.Marshal(map[string]any{
			"ids": taskIds,
		})
		if err != nil {
			logger.LogError(ctx, common.LogText("Get Task marshal body error: %v", err))
			continue
		}
		timeout := time.Second * 15
		requestCtx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(requestCtx, "POST", requestUrl, bytes.NewBuffer(body))
		if err != nil {
			cancel()
			logger.LogError(ctx, common.LogText("Get Task error: %v", err))
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("mj-api-secret", midjourneyChannel.Key)
		resp, err := service.GetHttpClient().Do(req)
		if err != nil {
			logger.LogError(ctx, common.LogText("Get Task Do req error: %v", err))
			cancel()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			logger.LogError(ctx, common.LogText("Get Task status code: %d", resp.StatusCode))
			resp.Body.Close()
			cancel()
			continue
		}
		responseBody, err := io.ReadAll(resp.Body)
		if err != nil {
			logger.LogError(ctx, common.LogText("Get Mjp Task parse body error: %v", err))
			resp.Body.Close()
			cancel()
			continue
		}
		var responseItems []dto.MidjourneyDto
		err = common.Unmarshal(responseBody, &responseItems)
		if err != nil {
			logger.LogError(ctx, common.LogText("Get Mjp Task parse body error2: %v, body: %s", err, string(responseBody)))
			resp.Body.Close()
			cancel()
			continue
		}
		resp.Body.Close()
		req.Body.Close()
		cancel()

		for _, responseItem := range responseItems {
			task := taskM[responseItem.MjId]
			if task == nil {
				logger.LogWarn(ctx, common.LogText("Midjourney task response ignored: unknown mj_id=%s", responseItem.MjId))
				continue
			}

			useTime := (time.Now().UnixNano() / int64(time.Millisecond)) - task.SubmitTime
			// 如果时间超过一小时，且进度不是100%，则认为任务失败
			if useTime > 3600000 && task.Progress != "100%" {
				responseItem.FailReason = "Upstream task timed out (over 1 hour)"
				responseItem.Status = "FAILURE"
			}
			// 部分上游只在单任务接口返回 imageUrls，列表响应里没有；任务成功且
			// 入库值仍为空时补查一次，避免新任务的查询结果一直是 null。
			if responseItem.Status == "SUCCESS" && len(responseItem.ImageUrls) == 0 && task.ImageUrls == "" {
				if fetched, err := fetchMidjourneyTask(ctx, midjourneyChannel, responseItem.MjId); err == nil {
					responseItem.ImageUrls = fetched.ImageUrls
				}
			}
			if !checkMjTaskNeedUpdate(task, responseItem) {
				continue
			}
			preStatus := task.Status
			task.Code = 1
			task.Progress = responseItem.Progress
			task.PromptEn = responseItem.PromptEn
			task.State = responseItem.State
			task.SubmitTime = responseItem.SubmitTime
			task.StartTime = responseItem.StartTime
			task.FinishTime = responseItem.FinishTime
			task.ImageUrl = responseItem.ImageUrl
			task.Status = responseItem.Status
			task.FailReason = responseItem.FailReason
			if responseItem.Properties != nil {
				propertiesStr, _ := common.Marshal(responseItem.Properties)
				task.Properties = string(propertiesStr)
			}
			if responseItem.Buttons != nil {
				buttonStr, _ := common.Marshal(responseItem.Buttons)
				task.Buttons = string(buttonStr)
			}
			// 映射 VideoUrl
			task.VideoUrl = responseItem.VideoUrl

			// 映射 ImageUrls - 将数组序列化为 JSON 字符串。上游没给值时保留已存的值，
			// 避免通知/轮询用空值覆盖回填过的结果。
			if len(responseItem.ImageUrls) > 0 {
				imageUrlsStr, err := common.Marshal(responseItem.ImageUrls)
				if err != nil {
					logger.LogError(ctx, common.LogText("failed to serialize ImageUrls: %v", err))
				} else {
					task.ImageUrls = string(imageUrlsStr)
				}
			}

			// 映射 VideoUrls - 将数组序列化为 JSON 字符串
			if responseItem.VideoUrls != nil && len(responseItem.VideoUrls) > 0 {
				videoUrlsStr, err := common.Marshal(responseItem.VideoUrls)
				if err != nil {
					logger.LogError(ctx, common.LogText("failed to serialize VideoUrls: %v", err))
					task.VideoUrls = "[]" // 失败时设置为空数组
				} else {
					task.VideoUrls = string(videoUrlsStr)
				}
			} else {
				task.VideoUrls = "" // 空值时清空字段
			}

			shouldReturnQuota := false
			if (task.Progress != "100%" && responseItem.FailReason != "") || (task.Progress == "100%" && task.Status == "FAILURE") {
				logger.LogInfo(ctx, common.LogText("%s failed: %s", task.MjId, task.FailReason))
				task.Progress = "100%"
				if task.Quota != 0 {
					shouldReturnQuota = true
				}
			}
			won, err := task.UpdateWithStatus(preStatus)
			if err != nil {
				logger.LogError(ctx, common.LogText("UpdateMidjourneyTask task error: %s", err.Error()))
			} else if won && shouldReturnQuota {
				service.RefundMidjourneyQuota(ctx, task, "Composition failed")
			}
		}
	}
	if report != nil && (ctx == nil || ctx.Err() == nil) {
		report(totalChannels, totalChannels)
	}
	return summary
}

func checkMjTaskNeedUpdate(oldTask *model.Midjourney, newTask dto.MidjourneyDto) bool {
	if oldTask.Code != 1 {
		return true
	}
	if oldTask.Progress != newTask.Progress {
		return true
	}
	if oldTask.PromptEn != newTask.PromptEn {
		return true
	}
	if oldTask.State != newTask.State {
		return true
	}
	if oldTask.SubmitTime != newTask.SubmitTime {
		return true
	}
	if oldTask.StartTime != newTask.StartTime {
		return true
	}
	if oldTask.FinishTime != newTask.FinishTime {
		return true
	}
	if oldTask.ImageUrl != newTask.ImageUrl {
		return true
	}
	if oldTask.Status != newTask.Status {
		return true
	}
	if oldTask.FailReason != newTask.FailReason {
		return true
	}
	if oldTask.FinishTime != newTask.FinishTime {
		return true
	}
	if oldTask.Progress != "100%" && newTask.FailReason != "" {
		return true
	}
	// 检查 VideoUrl 是否需要更新
	if oldTask.VideoUrl != newTask.VideoUrl {
		return true
	}
	// 检查 ImageUrls 是否需要更新
	if len(newTask.ImageUrls) > 0 {
		newImageUrlsStr, _ := common.Marshal(newTask.ImageUrls)
		if oldTask.ImageUrls != string(newImageUrlsStr) {
			return true
		}
	}
	// 检查 VideoUrls 是否需要更新
	if newTask.VideoUrls != nil && len(newTask.VideoUrls) > 0 {
		newVideoUrlsStr, _ := common.Marshal(newTask.VideoUrls)
		if oldTask.VideoUrls != string(newVideoUrlsStr) {
			return true
		}
	} else if oldTask.VideoUrls != "" {
		// 如果新数据没有 VideoUrls 但旧数据有，需要更新（清空）
		return true
	}

	return false
}

// midjourneyImageUrlsBackfillPayload narrows one backfill run. ChannelID and
// SinceSubmitTime are optional; zero means no filter.
type midjourneyImageUrlsBackfillPayload struct {
	ChannelID       int   `json:"channel_id,omitempty"`
	SinceSubmitTime int64 `json:"since_submit_time,omitempty"`
}

// midjourneyImageUrlsBackfillSummary is recorded as the system task result.
type midjourneyImageUrlsBackfillSummary struct {
	Scanned  int `json:"scanned"`
	Updated  int `json:"updated"`
	Failed   int `json:"failed"`
	Channels int `json:"channels"`
}

const (
	midjourneyBackfillPageSize = 200
	midjourneyTaskFetchTimeout = 15 * time.Second
)

// fetchMidjourneyTask reads one task through the channel's upstream
// /mj/task/{id}/fetch endpoint. Some upstreams only carry imageUrls there, not
// on the batch list response the poller uses.
func fetchMidjourneyTask(ctx context.Context, channel *model.Channel, mjId string) (dto.MidjourneyDto, error) {
	var task dto.MidjourneyDto
	if channel.BaseURL == nil {
		return task, fmt.Errorf("channel #%d has no base url", channel.Id)
	}
	requestCtx, cancel := context.WithTimeout(ctx, midjourneyTaskFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, fmt.Sprintf("%s/mj/task/%s/fetch", *channel.BaseURL, mjId), nil)
	if err != nil {
		return task, err
	}
	req.Header.Set("mj-api-secret", channel.Key)
	resp, err := service.GetHttpClient().Do(req)
	if err != nil {
		return task, err
	}
	responseBody, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return task, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return task, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	if err := common.Unmarshal(responseBody, &task); err != nil {
		return task, err
	}
	return task, nil
}

// runMidjourneyImageUrlsBackfillOnce re-reads historical Midjourney tasks from
// their upstream and stores imageUrls for the ones recorded before the gateway
// saved that field. Each task is queried through /mj/task/{id}/fetch because
// some upstreams only carry imageUrls on the single-task endpoint, not on the
// batch list response the poller uses. Tasks are paged by id so a long history
// need not fit in memory, and only non-empty results are written back.
func runMidjourneyImageUrlsBackfillOnce(ctx context.Context, payload midjourneyImageUrlsBackfillPayload, report func(processed, total int)) midjourneyImageUrlsBackfillSummary {
	summary := midjourneyImageUrlsBackfillSummary{}
	if ctx == nil {
		ctx = context.Background()
	}
	total := int(model.CountTasksMissingImageUrls(payload.ChannelID, payload.SinceSubmitTime))
	if total == 0 {
		return summary
	}
	logger.LogInfo(ctx, common.LogText("midjourney image urls backfill started: %d tasks", total))

	processed := 0
	afterId := 0
	for ctx.Err() == nil {
		tasks := model.GetTasksMissingImageUrls(afterId, midjourneyBackfillPageSize, payload.ChannelID, payload.SinceSubmitTime)
		if len(tasks) == 0 {
			break
		}
		afterId = tasks[len(tasks)-1].Id
		summary.Scanned += len(tasks)

		for _, task := range tasks {
			if ctx.Err() != nil {
				return summary
			}
			channel, err := model.CacheGetChannel(task.ChannelId)
			if err != nil || channel.BaseURL == nil {
				logger.LogError(ctx, common.LogText("midjourney image urls backfill: channel #%d unavailable: %v", task.ChannelId, err))
				summary.Failed++
				continue
			}
			item, err := fetchMidjourneyTask(ctx, channel, task.MjId)
			if err != nil {
				logger.LogError(ctx, common.LogText("midjourney image urls backfill: task %s fetch failed: %v", task.MjId, err))
				summary.Failed++
				continue
			}
			if len(item.ImageUrls) == 0 {
				continue
			}
			imageUrlsStr, err := common.Marshal(item.ImageUrls)
			if err != nil {
				summary.Failed++
				continue
			}
			if err := model.MjBulkUpdateByTaskIds([]int{task.Id}, map[string]any{"image_urls": string(imageUrlsStr)}); err != nil {
				logger.LogError(ctx, common.LogText("midjourney image urls backfill: update task %d failed: %v", task.Id, err))
				summary.Failed++
				continue
			}
			summary.Updated++
		}
		processed += len(tasks)
		if report != nil {
			report(processed, total)
		}
	}
	if report != nil && ctx.Err() == nil {
		report(total, total)
	}
	return summary
}

// CreateMidjourneyImageUrlsBackfillTask enqueues a one-off run that asks each
// upstream for historical tasks whose image_urls was never stored.
func CreateMidjourneyImageUrlsBackfillTask(c *gin.Context) {
	payload := midjourneyImageUrlsBackfillPayload{}
	if c.Request.ContentLength > 0 {
		if err := common.DecodeJson(c.Request.Body, &payload); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	task, created, err := service.EnqueueSystemTask(model.SystemTaskTypeMidjourneyBackfill, payload)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !created {
		common.ApiErrorStatus(c, http.StatusConflict, common.NewMessage("A Midjourney image URLs backfill task is already running or queued"), gin.H{"data": gin.H{
			"task_id": task.TaskID,
			"status":  task.Status,
		}})
		return
	}
	recordManageAudit(c, "midjourney.image_urls_backfill", map[string]any{
		"task_id":           task.TaskID,
		"channel_id":        payload.ChannelID,
		"since_submit_time": payload.SinceSubmitTime,
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"task_id": task.TaskID,
			"status":  task.Status,
		},
	})
}

func GetAllMidjourney(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)

	// 解析其他查询参数
	queryParams := model.TaskQueryParams{
		ChannelID:      c.Query("channel_id"),
		MjID:           c.Query("mj_id"),
		StartTimestamp: c.Query("start_timestamp"),
		EndTimestamp:   c.Query("end_timestamp"),
	}

	items := model.GetAllTasks(pageInfo.GetStartIdx(), pageInfo.GetPageSize(), queryParams)
	total := model.CountAllTasks(queryParams)

	if setting.MjForwardUrlEnabled {
		for i, midjourney := range items {
			midjourney.ImageUrl = system_setting.ServerAddress + "/mj/image/" + midjourney.MjId
			items[i] = midjourney
		}
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}

func GetUserMidjourney(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)

	userId := c.GetInt("id")

	queryParams := model.TaskQueryParams{
		MjID:           c.Query("mj_id"),
		StartTimestamp: c.Query("start_timestamp"),
		EndTimestamp:   c.Query("end_timestamp"),
	}

	items := model.GetAllUserTask(userId, pageInfo.GetStartIdx(), pageInfo.GetPageSize(), queryParams)
	total := model.CountAllUserTask(userId, queryParams)

	if setting.MjForwardUrlEnabled {
		for i, midjourney := range items {
			midjourney.ImageUrl = system_setting.ServerAddress + "/mj/image/" + midjourney.MjId
			items[i] = midjourney
		}
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}
