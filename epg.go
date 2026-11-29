package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Programme is the internal representation of a TV programme in the EPG.
type Programme struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Title string    `json:"title"`
	Desc  string    `json:"desc"`
}

// xmltvTimeFormat is the time format used by XMLTV, for example '20261129120000 +0800'.
const xmltvTimeFormat = "20060102150405 -0700"

// xmltvChannel is the 'channel' element of an XMLTV document
type xmltvChannel struct {
	ID           string   `xml:"id,attr"`
	DisplayNames []string `xml:"display-name"`
}

// xmltvProgramme is the 'programme' element of an XMLTV document
type xmltvProgramme struct {
	Start   string `xml:"start,attr"`
	Stop    string `xml:"stop,attr"`
	Channel string `xml:"channel,attr"`
	Title   string `xml:"title"`
	Desc    string `xml:"desc,omitempty"`
}

// xmltvDocument is the root 'tv' element of an XMLTV document. Channels
// must come before programmes, encoding/xml keeps the field order.
type xmltvDocument struct {
	XMLName    xml.Name         `xml:"tv"`
	Generator  string           `xml:"generator,attr,omitempty"`
	Channels   []xmltvChannel   `xml:"channel"`
	Programmes []xmltvProgramme `xml:"programme"`
}

// epgCache is the cache of EPG data.
//
// The cache is publish-once: fetchEPG builds a new map and updateEPGCache swaps
// it in under lock, so readers may keep using epgs or a slice of it after
// unlocking. Never modify a published map or its slices in place, publish a new
// map instead, or the unlocked readers will race.
//
// updateLock serializes updates and is always taken before lock, never after.
// The update path may read updateTime and successUpdateTime without lock,
// because only it writes them; all other code must take lock.
var epgCache struct {
	epgs              map[string][]Programme
	successUpdateTime time.Time
	updateTime        time.Time
	lock              sync.RWMutex
	updateLock        sync.Mutex
}

// fetchEPG fetches EPG data from the configured EPG URL
func fetchEPG() (map[string][]Programme, error) {
	cfg := getConfig()
	resp, err := http.Get(cfg.EPGURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch EPG: %s", resp.Status)
	}

	br := bufio.NewReader(resp.Body)
	var body io.Reader = br
	if magic, err := br.Peek(2); err != nil {
		return nil, err
	} else if magic[0] != 0x1f || magic[1] != 0x8b {
		// no op
	} else if zr, err := gzip.NewReader(br); err != nil {
		return nil, err
	} else {
		defer zr.Close()
		body = zr
	}

	epgs := make(map[string][]Programme)
	channelGroupForEach(func(group *ChannelGroup) {
		for _, ch := range group.Channels {
			epgs[ch.Name] = nil
		}
	})
	id2name := make(map[string]string)

	today := Date(time.Now())
	decoder := xml.NewDecoder(body)
	for {
		var st xml.StartElement
		if t, err := decoder.Token(); err == io.EOF {
			break
		} else if err != nil {
			slog.Warn("failed to get token", slog.String("error", err.Error()))
			return nil, err
		} else if tt, ok := t.(xml.StartElement); !ok {
			continue
		} else {
			st = tt
		}

		if st.Name.Local == "channel" {
			var ch xmltvChannel
			if err = decoder.DecodeElement(&ch, &st); err != nil {
				slog.Warn(
					"failed to decode channel",
					slog.String("error", err.Error()),
				)
				continue
			}
			for _, name := range ch.DisplayNames {
				if _, ok := epgs[name]; ok {
					id2name[ch.ID] = name
					break
				}
			}
			continue
		}

		if st.Name.Local == "programme" {
			var p xmltvProgramme
			if err = decoder.DecodeElement(&p, &st); err != nil {
				slog.Warn(
					"failed to decode programme",
					slog.String("error", err.Error()),
				)
				continue
			}

			chName := id2name[p.Channel]
			progs, ok := epgs[chName]
			if !ok {
				continue
			}

			start, err := time.Parse(xmltvTimeFormat, p.Start)
			if err != nil {
				slog.Warn(
					"cannot parse programme start time",
					slog.String("startTime", p.Start),
					slog.String("error", err.Error()),
				)
				continue
			}

			end, err := time.Parse(xmltvTimeFormat, p.Stop)
			if err != nil {
				slog.Warn(
					"cannot parse programme stop time",
					slog.String("stopTime", p.Stop),
					slog.String("error", err.Error()),
				)
				continue
			}

			if end.Before(today) {
				continue
			}

			epgs[chName] = append(progs, Programme{
				Start: start,
				End:   end,
				Title: p.Title,
				Desc:  p.Desc,
			})
		}
	}

	return epgs, nil
}

func updateEPGCache(force bool) error {
	if getConfig().EPGURL == "" {
		return fmt.Errorf("empty EPG url")
	}

	if !force {
		epgCache.lock.RLock()
		force = epgCache.updateTime.IsZero()
		epgCache.lock.RUnlock()
	}

	if force {
		epgCache.updateLock.Lock()
	} else if !epgCache.updateLock.TryLock() {
		return nil
	} else if time.Since(epgCache.successUpdateTime) < 6*time.Hour {
		epgCache.updateLock.Unlock()
		return nil
	} else if time.Since(epgCache.updateTime) < 10*time.Minute {
		epgCache.updateLock.Unlock()
		return nil
	}
	defer epgCache.updateLock.Unlock()

	epgs, err := fetchEPG()

	epgCache.lock.Lock()
	epgCache.updateTime = time.Now()
	if err == nil {
		epgCache.epgs = epgs
		epgCache.successUpdateTime = epgCache.updateTime
	}
	epgCache.lock.Unlock()

	if err == nil {
		slog.Info("EPG has been updated")
	} else {
		slog.Error("failed to update EPG", slog.String("error", err.Error()))
	}

	return err
}

func iptvGetEPG(w http.ResponseWriter, r *http.Request) {
	updateEPGCache(false)

	switch strings.ToLower(r.URL.Query().Get("fmt")) {
	case "", "json":
		iptvGetEPGJSON(w, r)
		return
	case "xml", "xmltv":
		iptvGetEPGXML(w, r)
		return
	default:
		http.Error(w, "unsupported format", http.StatusBadRequest)
		return
	}
}

func iptvGetEPGJSON(w http.ResponseWriter, r *http.Request) {
	ch := r.URL.Query().Get("ch")
	if ch == "" {
		http.Error(w, "missing channel name", http.StatusBadRequest)
		return
	}
	date := strings.ReplaceAll(r.URL.Query().Get("date"), "-", "")
	if date == "" {
		http.Error(w, "missing date", http.StatusBadRequest)
		return
	}
	start, err := time.ParseInLocation("20060102", date, time.Local)
	if err != nil {
		http.Error(w, "invalid date", http.StatusBadRequest)
		return
	}
	end := start.AddDate(0, 0, 1)

	type progJSONHelper struct {
		Start string `json:"start"`
		End   string `json:"end"`
		Title string `json:"title"`
		Desc  string `json:"desc"`
	}

	epgCache.lock.RLock()
	epgs := epgCache.epgs
	epgCache.lock.RUnlock()

	var progs []progJSONHelper
	for _, p := range epgs[ch] {
		if p.Start.Before(end) && p.End.After(start) {
			progs = append(progs, progJSONHelper{
				Start: p.Start.Format("15:04"),
				End:   p.End.Format("15:04"),
				Title: p.Title,
				Desc:  p.Desc,
			})
		}
	}
	if len(progs) == 0 {
		http.Error(w, "no programme data", http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "application/json;charset=UTF-8")

	jsonEPG := struct {
		ChannelName string           `json:"channel_name"`
		Date        string           `json:"date"`
		EpgData     []progJSONHelper `json:"epg_data"`
	}{
		ChannelName: ch,
		Date:        date,
		EpgData:     progs,
	}

	json.NewEncoder(w).Encode(jsonEPG)
}

func acceptsGzip(r *http.Request) bool {
	var gzipQ, starQ float64
	var hasGzip, hasStar bool

	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		coding, params, _ := strings.Cut(part, ";")
		coding = strings.ToLower(strings.TrimSpace(coding))
		if coding == "" {
			continue
		}

		q := 1.0
		for _, param := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(param, "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
				continue
			}
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				q = f
			}
		}

		switch coding {
		case "gzip":
			hasGzip, gzipQ = true, q
		case "*":
			hasStar, starQ = true, q
		}
	}

	if hasGzip {
		return gzipQ > 0
	}
	return hasStar && starQ > 0
}

func iptvGetEPGXML(w http.ResponseWriter, r *http.Request) {
	displayNames := make(map[string]string)
	channelGroupForEach(func(group *ChannelGroup) {
		for _, c := range group.Channels {
			if c.DisplayName != "" && c.DisplayName != c.Name {
				displayNames[c.Name] = c.DisplayName
			}
		}
	})

	doc := xmltvDocument{Generator: "MyIPTV"}

	epgCache.lock.RLock()
	epgs := epgCache.epgs
	epgCache.lock.RUnlock()

	names := make([]string, 0, len(epgs))
	for name, progs := range epgs {
		if len(progs) == 0 {
			continue
		}
		names = append(names, name)
	}
	// sort to make the output stable, map iteration is randomized
	sort.Strings(names)

	for _, name := range names {
		dispNames := []string{name}
		if dn, ok := displayNames[name]; ok {
			dispNames = append(dispNames, dn)
		}
		doc.Channels = append(doc.Channels, xmltvChannel{
			ID:           name,
			DisplayNames: dispNames,
		})

		for _, p := range epgs[name] {
			doc.Programmes = append(doc.Programmes, xmltvProgramme{
				Start:   p.Start.Format(xmltvTimeFormat),
				Stop:    p.End.Format(xmltvTimeFormat),
				Channel: name,
				Title:   p.Title,
				Desc:    p.Desc,
			})
		}
	}

	w.Header().Set("Content-Type", "application/xml;charset=UTF-8")
	w.Header().Set("Vary", "Accept-Encoding")

	// the document may be several megabytes, so compress it when the client
	// supports it. The output is not indented, indentation mostly adds size
	// and no player makes any use of it.
	var out io.Writer = w
	if acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		gw := gzip.NewWriter(w)
		defer gw.Close()
		out = gw
	}

	if _, err := io.WriteString(out, xml.Header); err != nil {
		return
	}
	if err := xml.NewEncoder(out).Encode(doc); err != nil {
		slog.Warn(
			"failed to write EPG in XMLTV format",
			slog.String("error", err.Error()),
		)
	}
}

func apiGetEPG(w http.ResponseWriter, r *http.Request) {
	ch := r.PathValue("channel")
	if ch == "" {
		http.Error(w, "missing channel name", http.StatusBadRequest)
		return
	}

	var start time.Time
	if d := strings.ReplaceAll(r.URL.Query().Get("date"), "-", ""); d != "" {
		tm, err := time.ParseInLocation("20060102", d, time.Local)
		if err != nil {
			http.Error(w, "invalid date", http.StatusBadRequest)
			return
		}
		start = tm
	}

	updateEPGCache(false)

	epgCache.lock.RLock()
	progs := epgCache.epgs[ch]
	epgCache.lock.RUnlock()

	if !start.IsZero() {
		end := start.AddDate(0, 0, 1)

		var fprogs []Programme
		for _, p := range progs {
			if p.Start.Before(end) && p.End.After(start) {
				fprogs = append(fprogs, p)
			}
		}
		progs = fprogs
	}

	if len(progs) == 0 {
		http.Error(w, "no programme data", http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	json.NewEncoder(w).Encode(progs)
}

func apiUpdateEPG(w http.ResponseWriter, _ *http.Request) {
	err := updateEPGCache(true)
	if err != nil {
		msg := "failed to update EPG: " + err.Error()
		http.Error(w, msg, http.StatusInternalServerError)
	}
}
