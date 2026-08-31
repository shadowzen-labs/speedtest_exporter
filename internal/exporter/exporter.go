package exporter

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/showwin/speedtest-go/speedtest"
	log "github.com/sirupsen/logrus"
)

const (
	namespace          = "speedtest"
	speedTestConfigURL = "https://www.speedtest.net/speedtest-config.php"
	bodyPreviewBytes   = 256
)

var (
	up = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "up"),
		"Was the last speedtest successful.",
		[]string{"test_uuid"}, nil,
	)
	scrapeDurationSeconds = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "scrape_duration_seconds"),
		"Time to preform last speed test",
		[]string{"test_uuid"}, nil,
	)
	latency = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "latency_seconds"),
		"Measured latency on last speed test",
		[]string{"test_uuid", "user_lat", "user_lon", "user_ip", "user_isp", "server_lat", "server_lon", "server_id", "server_name", "server_country", "distance"},
		nil,
	)
	// upload / download retain the historic (mislabelled) unit of
	// megabits/s * 2^20 so existing dashboards and alerts keep working.
	// Prefer uploadBytesPerSecond / downloadBytesPerSecond for new work.
	upload = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "upload_speed_Bps"),
		"DEPRECATED: last upload speedtest result as megabits/s * 2^20 (kept for backward compatibility, use speedtest_upload_bytes_per_second)",
		[]string{"test_uuid", "user_lat", "user_lon", "user_ip", "user_isp", "server_lat", "server_lon", "server_id", "server_name", "server_country", "distance"},
		nil,
	)
	download = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "download_speed_Bps"),
		"DEPRECATED: last download speedtest result as megabits/s * 2^20 (kept for backward compatibility, use speedtest_download_bytes_per_second)",
		[]string{"test_uuid", "user_lat", "user_lon", "user_ip", "user_isp", "server_lat", "server_lon", "server_id", "server_name", "server_country", "distance"},
		nil,
	)
	uploadBytesPerSecond = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "upload_bytes_per_second"),
		"Last upload speedtest result in bytes per second",
		[]string{"test_uuid", "user_lat", "user_lon", "user_ip", "user_isp", "server_lat", "server_lon", "server_id", "server_name", "server_country", "distance"},
		nil,
	)
	downloadBytesPerSecond = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "download_bytes_per_second"),
		"Last download speedtest result in bytes per second",
		[]string{"test_uuid", "user_lat", "user_lon", "user_ip", "user_isp", "server_lat", "server_lon", "server_id", "server_name", "server_country", "distance"},
		nil,
	)
)

// Exporter runs speedtest and exports them using
// the prometheus metrics package.
type Exporter struct {
	serverID       int
	serverFallback bool
}

type userInfoResponse struct {
	Users []speedtest.User `xml:"client"`
}

// New returns an initialized Exporter.
func New(serverID int, serverFallback bool) (*Exporter, error) {
	return &Exporter{
		serverID:       serverID,
		serverFallback: serverFallback,
	}, nil
}

// Describe describes all the metrics. It implements prometheus.Collector.
func (e *Exporter) Describe(ch chan<- *prometheus.Desc) {
	ch <- up
	ch <- scrapeDurationSeconds
	ch <- latency
	ch <- upload
	ch <- download
}

// Collect fetches the stats from Starlink dish and delivers them
// as Prometheus metrics. It implements prometheus.Collector.
func (e *Exporter) Collect(ch chan<- prometheus.Metric) {
	testUUID := uuid.New().String()
	start := time.Now()
	ok := e.speedtest(testUUID, ch)

	if ok {
		ch <- prometheus.MustNewConstMetric(
			up, prometheus.GaugeValue, 1.0,
			testUUID,
		)
		ch <- prometheus.MustNewConstMetric(
			scrapeDurationSeconds, prometheus.GaugeValue, time.Since(start).Seconds(),
			testUUID,
		)
	} else {
		ch <- prometheus.MustNewConstMetric(
			up, prometheus.GaugeValue, 0.0,
			testUUID,
		)
	}
}

func (e *Exporter) speedtest(testUUID string, ch chan<- prometheus.Metric) bool {
	log.WithFields(log.Fields{
		"server_id":       e.serverID,
		"server_fallback": e.serverFallback,
		"test_uuid":       testUUID,
	}).Info("starting speedtest scrape")

	speedtestClient := speedtest.New()
	user, err := fetchUserInfo(testUUID)
	if err != nil {
		log.Errorf("could not fetch user information: %s", err.Error())
		return false
	}
	speedtestClient.User = user

	log.WithField("test_uuid", testUUID).Debug("fetched speedtest user information")

	log.WithField("test_uuid", testUUID).Debug("fetching speedtest server list")
	serverList, err := speedtestClient.FetchServers()
	if err != nil {
		log.Errorf("could not fetch server list: %s", err.Error())
		return false
	}

	log.WithFields(log.Fields{
		"server_count": len(serverList),
		"test_uuid":    testUUID,
	}).Debug("fetched speedtest server list")

	if len(serverList) == 0 {
		log.WithField("test_uuid", testUUID).Error("speedtest server list was empty")
		return false
	}

	var server *speedtest.Server

	if e.serverID == -1 {
		server = serverList[0]
	} else {
		servers, err := serverList.FindServer([]int{e.serverID})
		if err != nil {
			log.Error(err)
			return false
		}

		if servers[0].ID != fmt.Sprintf("%d", e.serverID) && !e.serverFallback {
			log.Errorf("could not find your choosen server ID %d in the list of avaiable servers, server_fallback is not set so failing this test", e.serverID)
			return false
		}

		server = servers[0]
	}

	log.WithFields(log.Fields{
		"server_country": server.Country,
		"server_id":      server.ID,
		"server_name":    server.Name,
		"test_uuid":      testUUID,
	}).Info("selected speedtest server")

	ok := pingTest(testUUID, user, server, ch)
	ok = downloadTest(testUUID, user, server, ch) && ok
	ok = uploadTest(testUUID, user, server, ch) && ok

	return ok
}

func fetchUserInfo(testUUID string) (*speedtest.User, error) {
	start := time.Now()
	req, err := http.NewRequest(http.MethodGet, speedTestConfigURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", speedtest.DefaultUserAgent)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.WithFields(log.Fields{
			"duration_seconds": time.Since(start).Seconds(),
			"error":            err.Error(),
			"test_uuid":        testUUID,
			"url":              speedTestConfigURL,
		}).Error("speedtest user information request failed")
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.WithFields(log.Fields{
			"content_length":   resp.ContentLength,
			"duration_seconds": time.Since(start).Seconds(),
			"error":            err.Error(),
			"status":           resp.Status,
			"status_code":      resp.StatusCode,
			"test_uuid":        testUUID,
			"url":              speedTestConfigURL,
		}).Error("could not read speedtest user information response body")
		return nil, err
	}

	log.WithFields(log.Fields{
		"body_length":       len(body),
		"cf_ray":            resp.Header.Get("CF-Ray"),
		"content_length":    resp.ContentLength,
		"content_type":      resp.Header.Get("Content-Type"),
		"duration_seconds":  time.Since(start).Seconds(),
		"proto":             resp.Proto,
		"server":            resp.Header.Get("Server"),
		"status":            resp.Status,
		"status_code":       resp.StatusCode,
		"test_uuid":         testUUID,
		"transfer_encoding": resp.TransferEncoding,
		"url":               speedTestConfigURL,
	}).Debug("received speedtest user information response")

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		err := fmt.Errorf("unexpected status fetching user information: %s", resp.Status)
		log.WithFields(log.Fields{
			"body_length":  len(body),
			"body_preview": bodyPreview(body),
			"error":        err.Error(),
			"status":       resp.Status,
			"status_code":  resp.StatusCode,
			"test_uuid":    testUUID,
		}).Error("speedtest user information response was not successful")
		return nil, err
	}

	var users userInfoResponse
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&users); err != nil {
		log.WithFields(log.Fields{
			"body_length":  len(body),
			"body_preview": bodyPreview(body),
			"error":        err.Error(),
			"status":       resp.Status,
			"status_code":  resp.StatusCode,
			"test_uuid":    testUUID,
		}).Error("could not decode speedtest user information XML")
		return nil, err
	}

	if len(users.Users) == 0 {
		err := errors.New("failed to fetch user information")
		log.WithFields(log.Fields{
			"body_length": len(body),
			"error":       err.Error(),
			"status":      resp.Status,
			"status_code": resp.StatusCode,
			"test_uuid":   testUUID,
		}).Error("speedtest user information XML did not include a client element")
		return nil, err
	}

	log.WithFields(log.Fields{
		"client_count": len(users.Users),
		"test_uuid":    testUUID,
	}).Debug("decoded speedtest user information XML")

	return &users.Users[0], nil
}

func bodyPreview(body []byte) string {
	if len(body) > bodyPreviewBytes {
		body = body[:bodyPreviewBytes]
	}

	return string(body)
}

func pingTest(testUUID string, user *speedtest.User, server *speedtest.Server, ch chan<- prometheus.Metric) bool {
	err := server.PingTest(nil)
	if err != nil {
		log.Errorf("failed to carry out ping test: %s", err.Error())
		return false
	}

	ch <- prometheus.MustNewConstMetric(
		latency, prometheus.GaugeValue, server.Latency.Seconds(),
		testUUID,
		user.Lat,
		user.Lon,
		user.IP,
		user.Isp,
		server.Lat,
		server.Lon,
		server.ID,
		server.Name,
		server.Country,
		fmt.Sprintf("%f", server.Distance),
	)

	return true
}

func downloadTest(testUUID string, user *speedtest.User, server *speedtest.Server, ch chan<- prometheus.Metric) bool {
	err := server.DownloadTest()
	if err != nil {
		log.Errorf("failed to carry out download test: %s", err.Error())
		return false
	}

	labelValues := []string{
		testUUID,
		user.Lat,
		user.Lon,
		user.IP,
		user.Isp,
		server.Lat,
		server.Lon,
		server.ID,
		server.Name,
		server.Country,
		fmt.Sprintf("%f", server.Distance),
	}

	ch <- prometheus.MustNewConstMetric(
		download, prometheus.GaugeValue, server.DLSpeed.Mbps()*1024*1024, labelValues...,
	)
	ch <- prometheus.MustNewConstMetric(
		downloadBytesPerSecond, prometheus.GaugeValue, float64(server.DLSpeed), labelValues...,
	)

	return true
}

func uploadTest(testUUID string, user *speedtest.User, server *speedtest.Server, ch chan<- prometheus.Metric) bool {
	err := server.UploadTest()
	if err != nil {
		log.Errorf("failed to carry out upload test: %s", err.Error())
		return false
	}

	labelValues := []string{
		testUUID,
		user.Lat,
		user.Lon,
		user.IP,
		user.Isp,
		server.Lat,
		server.Lon,
		server.ID,
		server.Name,
		server.Country,
		fmt.Sprintf("%f", server.Distance),
	}

	ch <- prometheus.MustNewConstMetric(
		upload, prometheus.GaugeValue, server.ULSpeed.Mbps()*1024*1024, labelValues...,
	)
	ch <- prometheus.MustNewConstMetric(
		uploadBytesPerSecond, prometheus.GaugeValue, float64(server.ULSpeed), labelValues...,
	)

	return true
}
