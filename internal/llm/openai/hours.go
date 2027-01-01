package openai

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// A price can depend on the hour of the week, as that of DeepSeek does wherever it is sold. kode
// counts with a usual price and one for the hours of work, Monday to Friday; what cannot be said
// that way is unknown.

// window is a time of the week in UTC, from the first minute of a day up to the second.
type window struct {
	days     []time.Weekday
	from, to int
}

func (w window) covers(day time.Weekday, hour int) bool {
	return slices.Contains(w.days, day) && hour*60 >= w.from && hour*60 < w.to
}

var wholeWeek = []time.Weekday{time.Sunday, time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday, time.Saturday}

// weekdays are the days of these names, "mon" or "monday". It is nil when one is no day.
func weekdays(names []string) []time.Weekday {
	out := make([]time.Weekday, 0, len(names))
	for _, name := range names {
		i := slices.IndexFunc(wholeWeek, func(d time.Weekday) bool {
			return len(name) >= 3 && strings.HasPrefix(strings.ToLower(d.String()), strings.ToLower(name))
		})
		if i < 0 {
			return nil
		}
		out = append(out, wholeWeek[i])
	}
	return out
}

// weekly is the price that at gives for each hour of the week, or nil.
func weekly(at func(day time.Weekday, hour int) *config.ModelPricing) *config.ModelPricing {
	usual := at(time.Sunday, 0)
	if usual == nil {
		return nil
	}
	peak := config.PeakPricing{}
	for _, day := range wholeWeek {
		var hours [][2]int
		for hour := range 24 {
			p := at(day, hour)
			switch {
			case p == nil:
				return nil
			case *p == *usual:
				continue
			case day == time.Sunday || day == time.Saturday, peak.ModelPricing != (config.ModelPricing{}) && peak.ModelPricing != *p:
				return nil
			}
			peak.ModelPricing = *p
			if n := len(hours); n > 0 && hours[n-1][1] == hour {
				hours[n-1][1]++
			} else {
				hours = append(hours, [2]int{hour, hour + 1})
			}
		}
		switch {
		case day == time.Monday:
			peak.Hours = hours
		case day != time.Sunday && day != time.Saturday && !slices.Equal(hours, peak.Hours):
			return nil
		}
	}
	p := *usual
	if len(peak.Hours) > 0 {
		p.Peak = &peak
	}
	return &p
}

// hourlyPrice is that of OpenRouter: usual, and parts with the days and the hours, such as 100 for
// one o'clock, of another price.
func hourlyPrice(usual *config.ModelPricing, parts []entry, read func(entry) *config.ModelPricing) *config.ModelPricing {
	type rated struct {
		window
		price *config.ModelPricing
	}
	var all []rated
	for _, part := range parts {
		w := window{days: wholeWeek, to: 24 * 60}
		if part["utc_days"] != nil {
			w.days = weekdays(part.words("utc_days"))
		}
		from, to := part.hhmm("utc_start"), part.hhmm("utc_end")
		if part["utc_start"] != nil {
			if w.from, w.to = from, to; to == 0 {
				w.to = 24 * 60
			}
		}
		price := read(part)
		if price == nil || w.days == nil || w.from%60 != 0 || w.to%60 != 0 || w.from >= w.to || part["min_prompt_tokens"] != nil {
			return nil
		}
		all = append(all, rated{w, price})
	}
	return weekly(func(day time.Weekday, hour int) *config.ModelPricing {
		for _, r := range all {
			if r.covers(day, hour) {
				return r.price
			}
		}
		return usual
	})
}

// hhmm reads a time such as 130, for half past one, as minutes.
func (e entry) hhmm(name string) int {
	v, _ := e.number(name)
	return int(v)/100*60 + int(v)%100
}

// scheduledPrice is that of NanoGPT: a price without the discount of the hour, and the windows of
// the week in which a discount counts.
func scheduledPrice(effective entry, discounts []entry) *config.ModelPricing {
	n := names{"list_price.inputPer1kTokens", "list_price.outputPer1kTokens", "list_price.cacheReadInputPer1kTokens", "list_price.cacheWriteInputPer1kTokens"}
	usual := effective.price(perThousand, n)
	if usual == nil || len(discounts) != 1 || effective.text("currency") != "USD" || effective.text("unit") != "per_1k_tokens" {
		return nil
	}
	d := discounts[0]
	times, ok := d.number("multiplier")
	if !ok || times < 0 || d.text("kind") != "recurring_utc_window" || d.text("timezone") != "UTC" || len(d.words("applies_to")) < 3 {
		return nil
	}
	var windows []window
	for _, part := range d.parts("windows") {
		w := window{days: weekdays(part.words("days"))}
		var okFrom, okTo bool
		w.from, okFrom = clock(part.text("start_time"))
		w.to, okTo = clock(part.text("end_time"))
		if w.days == nil || !okFrom || !okTo || w.from%60 != 0 || w.to%60 != 0 || w.from >= w.to {
			return nil
		}
		windows = append(windows, w)
	}
	return weekly(func(day time.Weekday, hour int) *config.ModelPricing {
		if slices.ContainsFunc(windows, func(w window) bool { return w.covers(day, hour) }) {
			return timesPrice(usual, times)
		}
		return usual
	})
}

// clock reads a time such as 04:00 or 24:00 as minutes.
func clock(text string) (minutes int, ok bool) {
	hour, minute, _ := strings.Cut(text, ":")
	h, errHour := strconv.Atoi(hour)
	m, errMinute := strconv.Atoi(minute)
	return h*60 + m, errHour == nil && errMinute == nil && h >= 0 && h <= 24 && m >= 0 && m < 60
}

// timesPrice is p with every rate that many times as high.
func timesPrice(p *config.ModelPricing, times float64) *config.ModelPricing {
	if p == nil {
		return nil
	}
	out := config.ModelPricing{InputPer1M: p.InputPer1M * times, CachedPer1M: p.CachedPer1M * times, CacheWritePer1M: p.CacheWritePer1M * times, OutputPer1M: p.OutputPer1M * times}
	if p.LongPrompt != nil {
		out.LongPrompt = &config.LongPromptPricing{AboveTokens: p.LongPrompt.AboveTokens, ModelPricing: *timesPrice(&p.LongPrompt.ModelPricing, times)}
	}
	return &out
}
