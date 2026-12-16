package core

import (
	"encoding/json"
	"math"
	"slices"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/metrics"
	"github.com/evcc-io/evcc/db/settings"
	"github.com/evcc-io/evcc/hems/hems"
	"github.com/evcc-io/evcc/tariff"
	"github.com/evcc-io/evcc/util"
	"github.com/samber/lo"
)

// forecastSeries and solarDetails implement BytesMarshaler so MQTT publishes one
// json message per forecast key instead of decomposing every slot into its own
// topic (several thousand messages per update).
type forecastSeries [][]float64

var _ api.BytesMarshaler = (*forecastSeries)(nil)

func (s forecastSeries) MarshalBytes() ([]byte, error) {
	return json.Marshal(s)
}

type solarDetails struct {
	Scale            float64           `json:"scale"`                // trailing percentile solar scale factor, 1 if unscaled
	Nowcast          *float64          `json:"nowcast,omitempty"`    // produced/forecasted ratio of the last hour, at most the scale, if meaningful
	Hold             *solarHoldDetails `json:"hold,omitempty"`       // held correction after a day without production, if any
	Today            dailyDetails      `json:"today"`                // remaining today
	Tomorrow         dailyDetails      `json:"tomorrow"`             // tomorrow
	DayAfterTomorrow dailyDetails      `json:"dayAfterTomorrow"`     // day after tomorrow
	Timeseries       timeseries        `json:"timeseries,omitempty"` // timeseries of forecasted energy, adjusted if enabled
}

// solarHoldDetails is the held correction after a day without production
type solarHoldDetails struct {
	Ratio float64   `json:"ratio"`
	Since time.Time `json:"since"` // last time the condition was observed
}

var _ api.BytesMarshaler = (*solarDetails)(nil)

func (d solarDetails) MarshalBytes() ([]byte, error) {
	return json.Marshal(d)
}

type dailyDetails struct {
	Yield    float64 `json:"energy"`
	Complete bool    `json:"complete"`
}

// forecastRates publishes rates as [start, end, value] with the timestamps in
// unix seconds. The forecast is the largest payload evcc sends and RFC3339
// timestamps are two thirds of it. Estimates carry a trailing 1.
func forecastRates(rr api.Rates) forecastSeries {
	// keep nil for empty rates: shards are published without omitempty
	if len(rr) == 0 {
		return nil
	}

	return lo.Map(rr, func(r api.Rate, _ int) []float64 {
		res := []float64{float64(r.Start.Unix()), float64(r.End.Unix()), r.Value}
		if r.Estimate {
			res = append(res, 1)
		}
		return res
	})
}

// coveredShare returns the part of the consumption between powerFrom and powerTo that the
// available power covers. The consumption below powerFrom gets the available power first.
func coveredShare(available, powerFrom, powerTo float64) float64 {
	available = math.Max(0, available-powerFrom)

	power := powerTo - powerFrom
	share := math.Min(available, power) / power

	if math.IsNaN(share) {
		if available > 0 {
			share = 1
		} else {
			share = 0
		}
	}

	return share
}

// sourceShares returns the share of the consumption between powerFrom and powerTo that PV covers
// and the share the battery covers. PV comes before the battery, as in the energy attribution.
func (site *Site) sourceShares(powerFrom float64, powerTo float64) (pv, battery float64) {
	state := site.state()
	pvPower := math.Max(0, state.pvPower)

	pv = coveredShare(pvPower, powerFrom, powerTo)
	covered := coveredShare(pvPower+math.Max(0, state.battery.Power), powerFrom, powerTo)

	return pv, covered - pv
}

// autarky returns the share of a consumption covered by PV, directly or via the battery.
// stock is the PV share of the stored energy, an unknown stock counts as PV.
func autarky(pv, battery float64, stock *float64) float64 {
	if stock == nil {
		return pv + battery
	}
	return pv + battery**stock
}

// effectivePrice calculates the real energy price based on self-produced and grid-imported energy.
// Battery energy costs the price of the stored energy, or the feed-in price like PV while that is unknown.
func (site *Site) effectivePrice(pvShare, batteryShare float64, battery *float64) *float64 {
	grid, err := tariff.Now(site.GetTariff(api.TariffUsageGrid))
	if err != nil {
		return nil
	}

	feedin, err := tariff.Now(site.GetTariff(api.TariffUsageFeedIn))
	if err != nil {
		feedin = 0
	}

	batteryPrice := feedin
	if battery != nil {
		batteryPrice = *battery
	}

	effPrice := grid*(1-pvShare-batteryShare) + feedin*pvShare + batteryPrice*batteryShare
	return &effPrice
}

// effectiveCo2 calculates the amount of emitted co2 based on self-produced and grid-imported energy.
// Battery energy carries the CO2 of the stored energy, or none like PV while that is unknown.
func (site *Site) effectiveCo2(pvShare, batteryShare float64, battery *float64) *float64 {
	co2, err := tariff.Now(site.GetTariff(api.TariffUsageCo2))
	if err != nil {
		return nil
	}

	effCo2 := co2 * (1 - pvShare - batteryShare)
	if battery != nil {
		effCo2 += *battery * batteryShare
	}
	return &effCo2
}

func (site *Site) publishTariffs(pvShareHome, batteryShareHome, pvShareLoadpoints, batteryShareLoadpoints float64) {
	battery := site.state().battery
	site.publish(keys.AutarkyHome, autarky(pvShareHome, batteryShareHome, battery.PvShare))
	site.publish(keys.AutarkyLoadpoints, autarky(pvShareLoadpoints, batteryShareLoadpoints, battery.PvShare))

	if v, err := tariff.Now(site.GetTariff(api.TariffUsageGrid)); err == nil {
		site.publish(keys.TariffGrid, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageFeedIn)); err == nil {
		site.publish(keys.TariffFeedIn, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageCo2)); err == nil {
		site.publish(keys.TariffCo2, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageSolar)); err == nil {
		site.publish(keys.TariffSolar, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageTemperature)); err == nil {
		site.publish(keys.TariffTemperature, v)
	}
	if v := site.effectivePrice(pvShareHome, batteryShareHome, battery.Price); v != nil {
		site.publish(keys.TariffPriceHome, v)
	}
	if v := site.effectiveCo2(pvShareHome, batteryShareHome, battery.Co2); v != nil {
		site.publish(keys.TariffCo2Home, v)
	}
	if v := site.effectivePrice(pvShareLoadpoints, batteryShareLoadpoints, battery.Price); v != nil {
		site.publish(keys.TariffPriceLoadpoints, v)
	}
	if v := site.effectiveCo2(pvShareLoadpoints, batteryShareLoadpoints, battery.Co2); v != nil {
		site.publish(keys.TariffCo2Loadpoints, v)
	}

	if solar := tariff.Rates(site.GetTariff(api.TariffUsageSolar)); len(solar) > 0 {
		site.collectSolarForecast(solar)
	}

	site.publishForecast()
	site.persistTariffs()
}

// publishForecast publishes the forecasts, the solar forecast adjusted if enabled
func (site *Site) publishForecast() {
	fc := struct {
		Co2         forecastSeries `json:"co2,omitempty"`
		FeedIn      forecastSeries `json:"feedin,omitempty"`
		Grid        forecastSeries `json:"grid,omitempty"`
		Planner     forecastSeries `json:"planner,omitempty"`
		Solar       *solarDetails  `json:"solar,omitempty"`
		Temperature forecastSeries `json:"temperature,omitempty"`
	}{
		Co2:         forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageCo2))),
		FeedIn:      forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageFeedIn))),
		Planner:     forecastRates(tariff.Rates(site.GetTariff(api.TariffUsagePlanner))),
		Grid:        forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageGrid))),
		Temperature: forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageTemperature))),
	}

	if solar := tariff.Rates(site.GetTariff(api.TariffUsageSolar)); len(solar) > 0 {
		fc.Solar = new(site.solarDetails(solar, time.Now()))
	}

	site.publish(keys.Forecast, util.NewSharder(keys.Forecast, fc))
}

// persistTariffs stores tariff values once per 15min boundary. Like the meter
// collectors it is driven by the update loop, skipping the partial boot slot.
func (site *Site) persistTariffs() {
	slot := time.Now().Truncate(tariff.SlotDuration)

	last := site.tariffSlot
	site.tariffSlot = slot

	// skip repeat ticks within the slot and the partial boot slot
	if last.IsZero() || !slot.After(last) {
		return
	}

	value := func(u api.TariffUsage) *float64 {
		if r, err := tariff.At(site.GetTariff(u), slot); err == nil {
			return &r.Value
		}
		return nil
	}

	if err := metrics.PersistTariffs(slot,
		value(api.TariffUsageGrid),
		value(api.TariffUsageFeedIn),
		value(api.TariffUsageCo2),
		value(api.TariffUsageTemperature),
	); err != nil {
		site.log.ERROR.Printf("persist tariffs: %v", err)
	}
}

// forecastSlotEnergy is the energy expected in the slot covering now, integrated
// the same way as the published forecast so the persisted history matches the
// curve the UI draws. Beyond the forecast horizon it is zero.
func forecastSlotEnergy(solar api.Rates, now time.Time) float64 {
	slot := now.Truncate(tariff.SlotDuration)
	return solarEnergy(solar, slot, slot.Add(tariff.SlotDuration)) / 1e3
}

// collectSolarForecast records the raw forecast of the current slot, which the nowcast compares against
func (site *Site) collectSolarForecast(solar api.Rates) {
	if err := site.collectors[metrics.Forecast].SetEnergy(forecastSlotEnergy(solar, time.Now())); err != nil {
		site.log.ERROR.Printf("solar forecast collector: %v", err)
	}

	if r, err := tariff.At(site.GetTariff(api.TariffUsageTemperature), time.Now()); err == nil {
		if err := site.collectors[metrics.Temperature].SetSocTemp(r.Value, true); err != nil {
			site.log.ERROR.Printf("temperature collector soc_temp: %v", err)
		}
	}
}

func (site *Site) solarDetails(solar api.Rates, now time.Time) solarDetails {
	res := solarDetails{
		Scale: site.solarScale(),
	}
	nowcast := site.solarNowcast()
	if nowcast.ok {
		res.Nowcast = &nowcast.ratio
	}

	if site.GetSolarAdjusted() {
		hold := site.refreshSolarHold(nowcast, now)
		if hold != nil {
			res.Hold = &solarHoldDetails{Ratio: hold.Ratio, Since: hold.Time}
		}
		solar = scaleSolar(solar, correctedScale(res.Scale, nowcast, hold, now))
	}
	res.Timeseries = solarTimeseries(solar)

	last := solar[len(solar)-1].Start

	bod := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	eod := bod.AddDate(0, 0, 1)
	eot := eod.AddDate(0, 0, 1)

	res.Today = dailyDetails{
		Yield:    solarEnergy(solar, now, eod),
		Complete: !last.Before(eod),
	}
	res.Tomorrow = dailyDetails{
		Yield:    solarEnergy(solar, eod, eot),
		Complete: !last.Before(eot),
	}
	res.DayAfterTomorrow = dailyDetails{
		Yield:    solarEnergy(solar, eot, eot.AddDate(0, 0, 1)),
		Complete: !last.Before(eot.AddDate(0, 0, 1)),
	}

	return res
}

const (
	solarExportLimitShare   = 0.95          // inverters regulate slightly below the export limit
	solarNowcastSlots       = 4             // trailing 15min slots compared, 1h smooths passing clouds
	solarNowcastMinForecast = 0.3           // kWh forecasted in the window, below that the ratio is noise
	solarNowcastHorizon     = 2 * time.Hour // the nowcast fades back to the long-term scale over this time

	solarHoldRatio       = 0.1            // produced/forecasted ratio of a completed day below which the correction is held
	solarHoldMinForecast = 2.0            // kWh forecasted on that day, below that the day ratio is noise
	solarHoldRelease     = 0.5            // a nowcast above this ends the hold, the modules produce again
	solarHoldPlateau     = 48 * time.Hour // full correction this long: tomorrow is planned before today refreshes the hold
	solarHoldFade        = 24 * time.Hour // then it fades back to the long-term scale
)

// solarNowcastResult is the outcome of the metrics query behind the solar nowcast
type solarNowcastResult struct {
	ratio float64 // produced/forecasted of the last slots, at most the long-term scale
	raw   float64 // the same uncapped, a low long-term scale must not keep a hold
	day   float64 // produced/forecasted of the day so far, capped at 1
	ok    bool
	dayOk bool
}

// solarHold remembers a day on which the modules produced next to nothing despite the
// forecast, as with snow cover. Production cannot show it at night, but prices for
// the next day are already known and planned against then.
type solarHold struct {
	Ratio float64   `json:"ratio"`
	Time  time.Time `json:"time"` // last time the condition was observed
}

// solarNowcast returns the produced/forecasted solar ratio of the last completed
// slots. It catches what the forecast model misses for today (snow on the modules,
// low stratus), where the long-term scale is too coarse. The result is not ok when
// the data is not meaningful: night, boot or data gap, no pv metering, or
// curtailment, where reduced production says nothing about the forecast.
func (site *Site) solarNowcast() solarNowcastResult {
	now := time.Now()
	if site.solarCurtailment() {
		site.solarCurtailed.Store(&now)
		return solarNowcastResult{}
	}

	var res solarNowcastResult
	if site.solarNowcastCached == nil {
		res = site.querySolarNowcast(now)
	} else {
		// the window only changes with a new slot, so it is cached instead of
		// queried on every site update and optimizer run
		res, _ = site.solarNowcastCached()
	}

	if curtailed := site.solarCurtailed.Load(); curtailed != nil {
		res = res.withoutCurtailed(*curtailed, now)
	}
	return res
}

// solarCurtailment is true while production is reduced by HEMS or the static export limit
func (site *Site) solarCurtailment() bool {
	if curtailed := hems.Curtailed(site.hems); curtailed != nil && *curtailed {
		return true
	}
	limit := site.GetGridExportLimit()
	return limit > 0 && -site.state().gridPower >= limit*solarExportLimitShare
}

// withoutCurtailed drops the ratios whose period includes a curtailment
func (res solarNowcastResult) withoutCurtailed(curtailed, now time.Time) solarNowcastResult {
	if !curtailed.Before(solarNowcastStart(now)) {
		res.ok = false
	}
	if !curtailed.Before(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())) {
		res.dayOk = false
	}
	return res
}

func solarNowcastStart(now time.Time) time.Time {
	return now.Truncate(tariff.SlotDuration).Add(-solarNowcastSlots * tariff.SlotDuration)
}

func (site *Site) querySolarNowcast(now time.Time) solarNowcastResult {
	to := now.Truncate(tariff.SlotDuration)
	from := solarNowcastStart(now)
	bod := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	// one query per meter, as meters sharing a title would be merged into one series
	filters := []metrics.EnergyFilter{{Group: metrics.Forecast}}
	for _, dev := range site.pvMeters {
		filters = append(filters, metrics.EnergyFilter{Group: metrics.PV, Name: dev.Config().Name})
	}

	var series []metrics.Series
	for _, filter := range filters {
		s, err := metrics.QueryEnergy(bod, to, "15m", false, filter)
		if err != nil {
			site.log.ERROR.Printf("solar nowcast: %v", err)
			return solarNowcastResult{}
		}
		series = append(series, s...)
	}

	// the nowcast only lowers the forecast, a forecast too low in general is up to the long-term scale
	maxRatio := 1.0
	if site.solarScaleCached != nil {
		maxRatio = site.solarScale()
	}

	res := solarNowcastFromSeries(series, len(site.pvMeters), from, maxRatio)
	if res.ok {
		site.log.DEBUG.Printf("solar nowcast: ratio %.3f, day %.3f", res.ratio, res.day)
	}
	return res
}

// solarNowcastFromSeries compares produced and forecasted energy per slot. A meter without
// data in a slot reads as zero production, so only slots with a row of every pv meter
// and of the forecast are comparable. The window starts at from, the day ratio uses all slots
// and needs at least half of the day's forecast to be comparable.
func solarNowcastFromSeries(series []metrics.Series, pvMeters int, from time.Time, maxRatio float64) solarNowcastResult {
	type slot struct {
		energy float64
		meters int
	}
	pv := make(map[time.Time]slot)
	fcst := make(map[time.Time]float64)
	for _, s := range series {
		switch s.Group {
		case metrics.PV:
			for _, d := range s.Data {
				v := pv[d.Start]
				pv[d.Start] = slot{v.energy + d.Energy, v.meters + 1}
			}
		case metrics.Forecast:
			for _, d := range s.Data {
				fcst[d.Start] += d.Energy
			}
		}
	}

	var res solarNowcastResult
	if pvMeters == 0 {
		return res
	}

	var pvDay, fcstDay, fcstTotal, pvWin, fcstWin float64
	var winSlots int
	for start, f := range fcst {
		fcstTotal += f
		p, ok := pv[start]
		if !ok || p.meters != pvMeters {
			continue
		}
		pvDay += p.energy
		fcstDay += f
		if !start.Before(from) {
			pvWin += p.energy
			fcstWin += f
			winSlots++
		}
	}

	if winSlots == solarNowcastSlots {
		res.raw, res.ok = nowcastRatio(pvWin, fcstWin, math.Inf(1))
		res.ratio = min(res.raw, maxRatio)
	}

	if fcstDay >= solarHoldMinForecast && fcstDay >= fcstTotal/2 {
		res.day, res.dayOk = min(max(pvDay/fcstDay, 0), 1), true
	}

	return res
}

func (site *Site) refreshSolarHold(res solarNowcastResult, now time.Time) *solarHold {
	return site.updateSolarHold(res, solarDayDone(tariff.Rates(site.GetTariff(api.TariffUsageSolar)), now), now)
}

// solarDayDone is true once the forecast expects no relevant production for the rest
// of the day. Before that a morning dip would be mistaken for a day without production.
func solarDayDone(solar api.Rates, now time.Time) bool {
	eod := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	// a forecast ending before tonight says nothing about the rest of the day
	if len(solar) == 0 || solar[len(solar)-1].Start.Before(eod) {
		return false
	}
	return solarEnergy(solar, now, eod)/1e3 < solarNowcastMinForecast
}

// updateSolarHold sets, refreshes or clears the hold and returns it. The day ratio
// only counts once the day is done.
func (site *Site) updateSolarHold(res solarNowcastResult, dayDone bool, now time.Time) *solarHold {
	site.solarHoldMu.Lock()
	defer site.solarHoldMu.Unlock()

	prev := site.solarHold
	hold := prev

	switch {
	case dayDone && res.dayOk && res.day < solarHoldRatio:
		hold = &solarHold{Ratio: res.day, Time: now}
	case hold != nil && res.ok && res.raw > solarHoldRelease,
		hold != nil && dayDone && res.dayOk,
		hold != nil && now.Sub(hold.Time) > solarHoldPlateau+solarHoldFade:
		hold = nil
	}

	if hold != prev {
		site.solarHold = hold
		var err error
		if hold == nil {
			err = settings.Delete(keys.SolarHold)
		} else {
			err = settings.SetJson(keys.SolarHold, hold)
		}
		if err != nil {
			site.log.ERROR.Printf("solar hold: %v", err)
		}
	}

	return hold
}

// solarScaleFunc returns the scale of the solar forecast by slot start: 1 without
// adjustment, otherwise the long-term scale with the corrections from measured production
func (site *Site) solarScaleFunc(now time.Time) func(time.Time) float64 {
	if !site.GetSolarAdjusted() {
		return func(time.Time) float64 { return 1 }
	}
	nowcast := site.solarNowcast()
	return correctedScale(site.solarScale(), nowcast, site.refreshSolarHold(nowcast, now), now)
}

// correctedScale applies a held ratio first and the nowcast of the next slots of today
// on top. The hold stays for its plateau and then fades back to the long-term scale,
// the nowcast fades over its horizon. Slots that already started, like those since the
// full hour the chart starts with, get the correction of now.
func correctedScale(longTerm float64, nowcast solarNowcastResult, hold *solarHold, now time.Time) func(time.Time) float64 {
	eod := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())

	return func(start time.Time) float64 {
		if start.Before(now) {
			start = now
		}

		res := longTerm
		if hold != nil {
			w := 1 - float64(max(start.Sub(hold.Time)-solarHoldPlateau, 0))/float64(solarHoldFade)
			res += (hold.Ratio - res) * max(w, 0)
		}
		if nowcast.ok && start.Before(eod) {
			w := 1 - float64(start.Sub(now))/float64(solarNowcastHorizon)
			res += (nowcast.ratio - res) * max(w, 0)
		}
		return res
	}
}

// scaleSolar returns the solar forecast scaled by slot start
func scaleSolar(solar api.Rates, scale func(time.Time) float64) api.Rates {
	return lo.Map(solar, func(r api.Rate, _ int) api.Rate {
		r.Value *= scale(r.Start)
		return r
	})
}

// nowcastRatio is the capped produced/forecasted ratio, false for too little forecast
func nowcastRatio(produced, forecasted, maxRatio float64) (float64, bool) {
	if forecasted < solarNowcastMinForecast {
		return 0, false
	}
	return min(max(produced/forecasted, 0), maxRatio), true
}

const (
	solarScaleWindow     = 30  // trailing window of days to consider
	solarScaleMinSamples = 14  // minimum daily ratios before applying a scale
	solarScalePercentile = 0.5 // percentile of the daily ratio distribution to use
	solarScaleMinEnergy  = 0.5 // kWh, skip days where either side is too small for a meaningful ratio
)

// solarScale computes a scale factor for the solar forecast by sorting the daily
// produced/forecasted solar ratio over a trailing window of completed days and
// picking the value at a configured percentile (window: solarScaleWindow,
// percentile: solarScalePercentile). This captures the installation's systematic
// bias (soiling, shading, model error) instead of a single day's weather noise.
// The current (partial) day is excluded; returns 1 when there is not enough history.
//
// Depends only on completed days, so it's cached instead of recomputed per run.
//
// The result only depends on completed days, so it cannot change within a day. It is
// cached accordingly instead of being recomputed on every optimizer run.
func (site *Site) solarScale() float64 {
	scale, err := site.solarScaleCached()
	if err != nil {
		return 1
	}
	return scale
}

// querySolarScale does the actual metrics query and percentile calculation
// for solarScale, given the current beginning-of-day boundary.
func (site *Site) querySolarScale(bod time.Time) (float64, error) {
	from := bod.AddDate(0, 0, -solarScaleWindow)
	series, err := metrics.QueryEnergy(from, time.Now(), "day", true)
	if err != nil {
		return 0, err
	}

	pv := make(map[string]float64, solarScaleWindow)
	fcst := make(map[string]float64, solarScaleWindow)
	for _, s := range series {
		var m map[string]float64
		switch s.Group {
		case metrics.PV:
			m = pv
		case metrics.Forecast:
			m = fcst
		default:
			continue
		}
		for _, d := range s.Data {
			m[d.Start.Format("2006-01-02")] = d.Energy
		}
	}

	today := bod.Format("2006-01-02")
	ratios := make([]float64, 0, len(fcst))
	for day, f := range fcst {
		if r, ok := solarScaleRatio(pv[day], f); ok && day != today {
			ratios = append(ratios, r)
		}
	}

	scale, ok := percentileOf(ratios, solarScalePercentile, solarScaleMinSamples)
	if !ok {
		return 1, nil
	}
	site.log.DEBUG.Printf("solar scale P%.0f over %d days = %.3f", solarScalePercentile*100, len(ratios), scale)
	return scale, nil
}

// solarScaleRatio is the produced/forecasted ratio of a day if it counts for the long-term
// scale. Dark days are noise. A day without production against a healthy forecast is a
// fault (snow, inverter or metering outage), not a bias that should be projected onto
// the next solarScaleWindow days. The absolute minimum alone misses it on large systems.
func solarScaleRatio(produced, forecasted float64) (float64, bool) {
	if forecasted <= solarScaleMinEnergy || produced <= solarScaleMinEnergy {
		return 0, false
	}
	r := produced / forecasted
	return r, r >= solarHoldRatio
}

// percentileOf returns the p-th percentile (0..1) of values by nearest-rank on the
// sorted series, or false when fewer than minSamples are present.
func percentileOf(values []float64, p float64, minSamples int) (float64, bool) {
	if len(values) < minSamples {
		return 0, false
	}
	s := slices.Clone(values)
	slices.Sort(s)
	return s[int(p*float64(len(s)-1))], true
}

func (site *Site) isDynamicTariff(usage api.TariffUsage) bool {
	tariff := site.GetTariff(usage)
	return tariff != nil && tariff.Type() != api.TariffTypePriceStatic
}
