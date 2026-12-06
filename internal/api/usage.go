package api

import (
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/teatak/cart/v3"
)

const maxUsageDailyDays = 370

type dailyUsageResponse struct {
	Days []dailyUsageStat `json:"days"`
}

type dailyModelUsageStat struct {
	Model                 string `json:"model"`
	RequestCount          int    `json:"requestCount"`
	InputUncachedTokens   int    `json:"inputUncachedTokens"`
	InputCachedTokens     int    `json:"inputCachedTokens"`
	CacheCreationTokens   int    `json:"cacheCreationTokens"`
	OutputContentTokens   int    `json:"outputContentTokens"`
	OutputReasoningTokens int    `json:"outputReasoningTokens"`
	TotalTokens           int    `json:"totalTokens"`
}

type dailyUsageStat struct {
	Date                  string                `json:"date"`
	RequestCount          int                   `json:"requestCount"`
	InputUncachedTokens   int                   `json:"inputUncachedTokens"`
	InputCachedTokens     int                   `json:"inputCachedTokens"`
	CacheCreationTokens   int                   `json:"cacheCreationTokens"`
	OutputContentTokens   int                   `json:"outputContentTokens"`
	OutputReasoningTokens int                   `json:"outputReasoningTokens"`
	TotalTokens           int                   `json:"totalTokens"`
	Models                []dailyModelUsageStat `json:"models,omitempty"`
}

func (s *Server) getDailyUsage(c *cart.Context) error {
	days, err := usageDays(c.Request.URL.Query().Get("days"))
	if err != nil {
		return badRequest(c, "invalid days")
	}
	loc := time.Local
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	from := today.AddDate(0, 0, -(days - 1))
	to := today.AddDate(0, 0, 1)

	hours, err := s.store.UsageHourlyStats(c.Request.Context(), from, to)
	if err != nil {
		return s.fail(c, err)
	}

	byDate := make(map[string]int, days)
	out := make([]dailyUsageStat, 0, days)
	for day := from; !day.After(today); day = day.AddDate(0, 0, 1) {
		date := day.Format("2006-01-02")
		stat := dailyUsageStat{Date: date}
		out = append(out, stat)
		byDate[date] = len(out) - 1
	}
	byDateModel := make([]map[string]*dailyModelUsageStat, len(out))
	for _, hour := range hours {
		date := hour.HourStartAt.In(loc).Format("2006-01-02")
		index, ok := byDate[date]
		if !ok {
			continue
		}
		total := hour.TotalTokens()
		stat := &out[index]
		stat.RequestCount += hour.RequestCount
		stat.InputUncachedTokens += hour.InputUncachedTokens
		stat.InputCachedTokens += hour.InputCachedTokens
		stat.CacheCreationTokens += hour.CacheCreationTokens
		stat.OutputContentTokens += hour.OutputContentTokens
		stat.OutputReasoningTokens += hour.OutputReasoningTokens
		stat.TotalTokens += total

		models := byDateModel[index]
		if models == nil {
			models = make(map[string]*dailyModelUsageStat)
			byDateModel[index] = models
		}
		modelStat := models[hour.Model]
		if modelStat == nil {
			modelStat = &dailyModelUsageStat{Model: hour.Model}
			models[hour.Model] = modelStat
		}
		modelStat.RequestCount += hour.RequestCount
		modelStat.InputUncachedTokens += hour.InputUncachedTokens
		modelStat.InputCachedTokens += hour.InputCachedTokens
		modelStat.CacheCreationTokens += hour.CacheCreationTokens
		modelStat.OutputContentTokens += hour.OutputContentTokens
		modelStat.OutputReasoningTokens += hour.OutputReasoningTokens
		modelStat.TotalTokens += total
	}
	for index, models := range byDateModel {
		if len(models) == 0 {
			continue
		}
		list := make([]dailyModelUsageStat, 0, len(models))
		for _, stat := range models {
			list = append(list, *stat)
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].TotalTokens != list[j].TotalTokens {
				return list[i].TotalTokens > list[j].TotalTokens
			}
			if list[i].RequestCount != list[j].RequestCount {
				return list[i].RequestCount > list[j].RequestCount
			}
			return list[i].Model < list[j].Model
		})
		out[index].Models = list
	}
	c.JSON(http.StatusOK, dailyUsageResponse{Days: out})
	return nil
}

func usageDays(raw string) (int, error) {
	if raw == "" {
		return 365, nil
	}
	days, err := strconv.Atoi(raw)
	if err != nil {
		return 0, err
	}
	if days < 1 {
		return 0, strconv.ErrSyntax
	}
	if days > maxUsageDailyDays {
		days = maxUsageDailyDays
	}
	return days, nil
}
