package blog

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

var (
	ErrUserNotFound        = errors.New("blog user not found")
	ErrUserExists          = errors.New("blog username already exists")
	ErrDraftNotFound       = errors.New("draft not found")
	ErrDraftNeverPublished = errors.New("draft has never been published")
	ErrConflict            = errors.New("optimistic lock conflict")
	ErrProjectNotFound     = errors.New("project not found")
	ErrTagNotFound         = errors.New("tag not found")
	ErrCliTokenNotFound    = errors.New("cli token not found")
	ErrCliTokenNameExists  = errors.New("cli token name already exists")
	ErrAssetNotFound       = errors.New("asset not found")
	ErrReportDateConflict  = errors.New("report for this date/week already exists")
	ErrReportVisibility    = errors.New("reports must be private")
)

// slugRegexp 允许小写字母、数字、连字符与中文（Han），全站唯一。
// 不以连字符开头/结尾，不连续连字符。
var slugRegexp = regexp.MustCompile(`^[a-z0-9\p{Han}]+(?:-[a-z0-9\p{Han}]+)*$`)

// ValidSlug 校验 slug：非空、只含小写字母/数字/连字符、不以连字符开头或结尾。
func ValidSlug(slug string) bool {
	return slug != "" && slugRegexp.MatchString(slug)
}

func encodeID(id int64) string {
	return strconv.FormatInt(id, 10)
}

// blogUserID 从 gin.Context 取 BlogAuthRequired 注入的 blog 用户 ID。
func blogUserID(c *gin.Context) int64 {
	v, _ := c.Get("blogUserID")
	id, _ := v.(int64)
	return id
}

func parseIDParam(c *gin.Context, key string) (int64, bool) {
	s := c.Param(key)
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return 0, false
	}
	return id, true
}

// strPtr 返回 *string，供请求体与测试构造指针字段。
func strPtr(s string) *string { return &s }

// ValidKind 校验文档类型。
func ValidKind(kind string) bool {
	return kind == KindPost || kind == KindDaily || kind == KindWeekly
}

// WeekMonday 返回给定日期所在周的周一（UTC 日历日）。
func WeekMonday(t time.Time) time.Time {
	offset := (int(t.Weekday()) + 6) % 7 // Monday=0, ..., Sunday=6
	return time.Date(t.Year(), t.Month(), t.Day()-offset, 0, 0, 0, 0, time.UTC)
}

// NormalizeReportDate 校验并规范化 kind + reportDate：
//   - post 不允许带 reportDate（空串返回 nil）；
//   - daily 必须是 YYYY-MM-DD；
//   - weekly 必须是 YYYY-MM-DD（或 YYYY-Www），并规范化到所在周的周一 YYYY-MM-DD。
func NormalizeReportDate(kind string, raw *string) (*string, error) {
	if kind == "" {
		kind = KindPost
	}
	if !ValidKind(kind) {
		return nil, fmt.Errorf("invalid kind: %s", kind)
	}
	if kind == KindPost {
		if raw != nil && *raw != "" {
			return nil, errors.New("普通文章不能设置 reportDate")
		}
		return nil, nil
	}
	if raw == nil || *raw == "" {
		return nil, errors.New("日报/周报必须提供 reportDate (YYYY-MM-DD)")
	}
	if kind == KindWeekly {
		ws, _, err := WeekBounds(*raw)
		if err != nil {
			return nil, err
		}
		return &ws, nil
	}
	t, err := time.Parse("2006-01-02", *raw)
	if err != nil {
		return nil, errors.New("reportDate 格式须为 YYYY-MM-DD")
	}
	formatted := t.Format("2006-01-02")
	return &formatted, nil
}

// WeekBounds 接收 YYYY-MM-DD 或 ISO 周字符串（如 2026-W50 / 2026-w50），
// 返回该周的 [weekStart(周一), weekEnd(周日)]。
func WeekBounds(input string) (string, string, error) {
	var t time.Time
	if len(input) == 8 && (input[4] == '-' && (input[5] == 'W' || input[5] == 'w')) {
		year, err1 := strconv.Atoi(input[:4])
		week, err2 := strconv.Atoi(input[6:])
		if err1 != nil || err2 != nil || week < 1 || week > 53 {
			return "", "", errors.New("周格式须为 YYYY-Www 或 YYYY-MM-DD")
		}
		// 从当年 1 月 4 日（ISO 第 1 周必含该日）推算周一，再加 (week-1)*7 天
		jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
		w1Mon := WeekMonday(jan4)
		mon := w1Mon.AddDate(0, 0, (week-1)*7)
		isoY, isoW := mon.ISOWeek()
		if isoY != year || isoW != week {
			return "", "", fmt.Errorf("%s 不是有效的 ISO 周", input)
		}
		t = mon
	} else {
		parsed, err := time.Parse("2006-01-02", input)
		if err != nil {
			return "", "", errors.New("日期格式须为 YYYY-MM-DD 或 YYYY-Www")
		}
		t = parsed
	}
	mon := WeekMonday(t)
	sun := mon.AddDate(0, 0, 6)
	return mon.Format("2006-01-02"), sun.Format("2006-01-02"), nil
}
