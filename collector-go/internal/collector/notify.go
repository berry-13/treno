package collector

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// notifications.ts + apns.ts (§61).

const (
	notifyRateLimitMs = 10 * 60_000
	etaMoveMs         = 2 * 60_000
)

type apnsConfig struct{ keyPath, keyID, teamID, topic string }

func apnsCfg() *apnsConfig {
	c := apnsConfig{os.Getenv("TRENO_APNS_KEY_PATH"), os.Getenv("TRENO_APNS_KEY_ID"), os.Getenv("TRENO_APNS_TEAM_ID"), os.Getenv("TRENO_APNS_TOPIC")}
	if c.keyPath == "" || c.keyID == "" || c.teamID == "" || c.topic == "" {
		return nil
	}
	return &c
}

func apnsConfigured() bool {
	c := apnsCfg()
	if c == nil {
		return false
	}
	_, err := os.Stat(c.keyPath)
	return err == nil
}

var (
	jwtMu    sync.Mutex
	jwtToken string
	jwtExp   int64
)

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// providerJwt is apns.ts providerJwt: ES256 (raw r||s), cached ~50 min.
func providerJwt(c *apnsConfig) (string, error) {
	jwtMu.Lock()
	defer jwtMu.Unlock()
	now := core.Now() / 1000
	if jwtToken != "" && jwtExp-60 > now {
		return jwtToken, nil
	}
	header := core.Stringify(core.Obj{{K: "alg", V: "ES256"}, {K: "kid", V: c.keyID}})
	payload := core.Stringify(core.Obj{{K: "iss", V: c.teamID}, {K: "iat", V: float64(now)}})
	input := b64url([]byte(header)) + "." + b64url([]byte(payload))
	pemBytes, err := os.ReadFile(c.keyPath)
	if err != nil {
		return "", err
	}
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return "", errors.New("apns: key is not PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return "", err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return "", errors.New("apns: key is not ECDSA")
	}
	h := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, ek, h[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	jwtToken = input + "." + b64url(sig)
	jwtExp = now + 3000
	return jwtToken, nil
}

var apnsClient = &http.Client{Timeout: 8 * time.Second} // HTTP/2 over TLS, 8 s hard timeout

// sendApns is apns.ts sendApns.
func sendApns(token, title, body string) bool {
	c := apnsCfg()
	if c == nil {
		return false
	}
	host := "https://api.push.apple.com:443"
	if os.Getenv("TRENO_APNS_SANDBOX") == "1" {
		host = "https://api.sandbox.push.apple.com:443"
	}
	jwt, err := providerJwt(c)
	if err != nil {
		core.Warn("apns: send failed", core.F("error", core.ErrStr(err)))
		return false
	}
	payload := core.Stringify(core.Obj{{K: "aps", V: core.Obj{{K: "alert", V: core.Obj{{K: "title", V: title}, {K: "body", V: body}}}, {K: "sound", V: "default"}}}})
	req, _ := http.NewRequest("POST", host+"/3/device/"+core.EncodeURIComponent(token), bytes.NewBufferString(payload))
	req.Header.Set("authorization", "bearer "+jwt)
	req.Header.Set("apns-topic", c.topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("content-type", "application/json")
	res, err := apnsClient.Do(req)
	if err != nil {
		if !errors.Is(err, http.ErrHandlerTimeout) {
			core.Warn("apns: send failed", core.F("error", core.ErrStr(err)))
		}
		return false
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		reason := string(b)
		reason = core.UTF16Slice(reason, 200)
		core.Warn("apns: rejected", core.F("status", float64(res.StatusCode)), core.F("reason", reason))
	}
	return res.StatusCode == 200
}

// notifyWatchers is notifications.ts notifyWatchers.
func (c *Collector) notifyWatchers(runID float64, st *fusedState, risk bool) {
	if !apnsConfigured() {
		return
	}
	db := c.db
	watches := db.Query("SELECT * FROM device_watches WHERE run_id=?", runID)
	if len(watches) == 0 {
		return
	}
	now := core.NowF()
	for _, w := range watches {
		token := w.S("token").V
		if last := w.F("last_notified_at"); last.Valid && now-last.V < notifyRateLimitMs {
			continue
		}
		type notice struct{ title, body, kind string }
		var notices []notice
		etaN := w.F("eta_p50_notified")
		if st.status == "cancelled" && !(w.F("cancelled_notified").Valid && w.F("cancelled_notified").V == 1) {
			notices = append(notices, notice{"Train " + st.trainNumber + " cancelled", "Your watched train is not running. Check departures for another service.", "cancelled"})
		} else if st.est != nil && etaN.Valid && math.Abs(st.est.p50-etaN.V) > etaMoveMs {
			moved := core.JSRound((st.est.p50 - etaN.V) / 60_000)
			sign := ""
			if moved > 0 {
				sign = "+"
			}
			hm := time.UnixMilli(int64(st.est.p50)).In(core.Rome).Format("15:04")
			notices = append(notices, notice{"Train " + st.trainNumber + " estimate moved " + sign + strconv.FormatFloat(moved, 'f', -1, 64) + " min", "Updated arrival: " + hm, "eta"})
		}
		if risk && !(w.F("risk_notified").Valid && w.F("risk_notified").V == 1) {
			notices = append(notices, notice{"Delays building ahead of train " + st.trainNumber, "Trains ahead are losing time. Your arrival may move later.", "risk"})
		}
		if len(notices) == 0 {
			if !etaN.Valid && st.est != nil {
				db.Run("UPDATE device_watches SET eta_p50_notified=? WHERE token=? AND run_id=?", st.est.p50, token, runID)
			}
			continue
		}
		n := notices[0]
		var p50 core.NullF
		if st.est != nil {
			p50 = core.F64(st.est.p50)
		}
		c.spawnNoLock(func() {
			ok := sendApns(token, n.title, n.body)
			if !ok {
				return
			}
			c.db.Lock()
			defer c.db.Unlock()
			db.Run("UPDATE device_watches SET eta_p50_notified=COALESCE(?, eta_p50_notified), cancelled_notified=CASE WHEN ?='cancelled' THEN 1 ELSE cancelled_notified END, risk_notified=CASE WHEN ?='risk' THEN 1 ELSE risk_notified END, last_notified_at=? WHERE token=? AND run_id=?",
				p50, n.kind, n.kind, core.NowF(), token, runID)
		})
	}
}

// pruneWatches is notifications.ts pruneWatches.
func pruneWatches(db *core.DB) {
	db.Run("DELETE FROM device_watches WHERE run_id IN (SELECT r.id FROM train_runs r WHERE r.service_date < date('now','-2 day'))")
}
