package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	defaultFacebookFBDownloaderAjaxURL = "https://fbdownloader.to/api/ajaxSearch"
	defaultFacebookFGetProcessURL      = "https://fget.io/process"
	facebookDefaultFilename            = "facebook.mp4"
	facebookDefaultMIMEType            = "video/mp4"
	facebookFilenamePrefix             = "facebook_"
	facebookFGetLocale                 = "en"
	facebookDownloadUserAgent          = "Mozilla/5.0 (X11; Linux x86_64) " +
		"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	facebookDefaultHDQualityScore     = 720
	facebookDefaultSDQualityScore     = 360
	facebookDownloadCandidateCapacity = 4
	facebookMaxReplyAttachments       = 10
	facebookMaxUploadBytes            = 10 << 20
	facebookWarningText               = "Warning: Facebook content unavailable"
)

var (
	facebookURLRegexp = regexp.MustCompile(
		`(?i)\b(?:https?://)?(?:[\w-]+\.)?(?:facebook\.com|fb\.watch)/[^\s<>()]+`,
	)
	facebookFilenameRegexp = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
	facebookQualityRegexp  = regexp.MustCompile(`(\d{3,4})`)
)

const facebookRequestContextErrorFormat = "facebook request context: %w"

type facebookFetcher interface {
	fetch(
		ctx context.Context,
		rawURL string,
	) (facebookVideoContent, error)
}

type facebookScraper interface {
	Post(url string, contentType string, body io.Reader) (*http.Response, error)
}

type facebookClient struct {
	httpClient          *http.Client
	scraper             facebookScraper
	fbDownloaderAjaxURL string
	fgetProcessURL      string
	compressorURL       string
	pollInterval        time.Duration
}

type facebookVideoContent struct {
	ResolvedURL string
	DownloadURL string
	MediaPart   contentPart
}

type facebookDownloadCandidate struct {
	QualityLabel string
	Score        int
	DirectURL    string
}

func (content facebookVideoContent) resolvedURL() string {
	return strings.TrimSpace(content.ResolvedURL)
}

func (content facebookVideoContent) mediaPart() contentPart {
	return content.MediaPart
}

func newFacebookClient(httpClient *http.Client) facebookClient {
	return facebookClient{
		httpClient:          httpClient,
		scraper:             httpClient,
		fbDownloaderAjaxURL: defaultFacebookFBDownloaderAjaxURL,
		fgetProcessURL:      defaultFacebookFGetProcessURL,
		compressorURL:       defaultAutocompressorBaseURL,
		pollInterval:        autocompressorDefaultPollInterval,
	}
}

func (instance *bot) prepareFacebookAugmentation(
	ctx context.Context,
	loadedConfig config,
	providerSlashModel string,
	urlExtractionText string,
) (preparedConversationAugmentation, error) {
	if instance.facebook == nil {
		return emptyPreparedConversationAugmentation(), nil
	}

	facebookURLs := extractFacebookURLs(urlExtractionText)
	if len(facebookURLs) == 0 {
		return emptyPreparedConversationAugmentation(), nil
	}

	videoContents, warnings := fetchDownloadedVideos(
		ctx,
		facebookURLs,
		func(fetchCtx context.Context, rawURL string) (facebookVideoContent, error) {
			return instance.facebook.fetch(fetchCtx, rawURL)
		},
		"fetch facebook content",
		facebookWarningText,
	)
	if len(videoContents) == 0 {
		return warningPreparedConversationAugmentation(warnings), nil
	}

	return prepareDownloadedVideoAugmentation(
		ctx,
		downloadedVideoAugmentationRequest[facebookVideoContent]{
			instance:           instance,
			loadedConfig:       loadedConfig,
			providerSlashModel: providerSlashModel,
			videoContents:      videoContents,
			warnings:           warnings,
			warningText:        facebookWarningText,
			label:              "facebook",
		},
	)
}

func extractFacebookURLs(text string) []string {
	text = normalizedURLExtractionText(text)

	matches := facebookURLRegexp.FindAllString(text, -1)
	normalizedURLs := make([]string, 0, len(matches))
	seenURLs := make(map[string]struct{}, len(matches))

	for _, match := range matches {
		normalizedURL, err := normalizeFacebookURL(match)
		if err != nil {
			continue
		}

		if _, seen := seenURLs[normalizedURL]; seen {
			continue
		}

		seenURLs[normalizedURL] = struct{}{}
		normalizedURLs = append(normalizedURLs, normalizedURL)
	}

	return normalizedURLs
}

func normalizeFacebookURL(rawURL string) (string, error) {
	cleanedURL := cleanWebsiteURL(rawURL)
	if cleanedURL == "" {
		return "", fmt.Errorf("empty facebook url: %w", os.ErrInvalid)
	}

	if !strings.Contains(cleanedURL, "://") {
		cleanedURL = "https://" + cleanedURL
	}

	parsedURL, err := url.Parse(cleanedURL)
	if err != nil {
		return "", fmt.Errorf("parse facebook url %q: %w", rawURL, err)
	}

	if !isWebsiteScheme(parsedURL.Scheme) || strings.TrimSpace(parsedURL.Hostname()) == "" {
		return "", fmt.Errorf("unsupported facebook url %q: %w", rawURL, os.ErrInvalid)
	}

	if !isFacebookHost(parsedURL.Hostname()) {
		return "", fmt.Errorf("unsupported facebook host in %q: %w", rawURL, os.ErrInvalid)
	}

	parsedURL.Scheme = strings.ToLower(parsedURL.Scheme)
	parsedURL.Host = strings.ToLower(parsedURL.Host)
	parsedURL.Fragment = ""

	return parsedURL.String(), nil
}

func (client facebookClient) fetch(
	ctx context.Context,
	rawURL string,
) (facebookVideoContent, error) {
	normalizedURL, err := normalizeFacebookURL(rawURL)
	if err != nil {
		return facebookVideoContent{}, err
	}

	videoContent, primaryErr := client.fetchWithFBDownloader(ctx, normalizedURL)
	if primaryErr == nil {
		return videoContent, nil
	}

	fallbackContent, fallbackErr := client.fetchWithFGet(ctx, normalizedURL)
	if fallbackErr == nil {
		return fallbackContent, nil
	}

	return facebookVideoContent{}, fmt.Errorf(
		"fetch facebook content: primary (%w), fallback (%w)",
		primaryErr,
		fallbackErr,
	)
}

func (client facebookClient) fetchWithFBDownloader(
	ctx context.Context,
	normalizedURL string,
) (facebookVideoContent, error) {
	downloadCandidates, err := client.fetchFBDownloaderDownloadCandidates(ctx, normalizedURL)
	if err != nil {
		return facebookVideoContent{}, fmt.Errorf("parse fbdownloader search results: %w", err)
	}

	return client.downloadFacebookVideo(ctx, normalizedURL, downloadCandidates, client.fbDownloaderAjaxURL)
}

func (client facebookClient) fetchWithFGet(
	ctx context.Context,
	normalizedURL string,
) (facebookVideoContent, error) {
	downloadCandidates, err := client.fetchFGetDownloadCandidates(ctx, normalizedURL)
	if err != nil {
		return facebookVideoContent{}, fmt.Errorf("parse fget search results: %w", err)
	}

	return client.downloadFacebookVideo(ctx, normalizedURL, downloadCandidates, client.fgetProcessURL)
}

func (client facebookClient) downloadFacebookVideo(
	ctx context.Context,
	normalizedURL string,
	downloadCandidates []facebookDownloadCandidate,
	providerURL string,
) (facebookVideoContent, error) {
	var lastErr error

	for _, candidate := range downloadCandidates {
		downloadURL := strings.TrimSpace(candidate.DirectURL)

		videoBytes, mimeType, filename, err := client.downloadVideo(
			ctx,
			downloadURL,
			normalizedURL,
			providerURL,
		)
		if err != nil {
			lastErr = fmt.Errorf("download facebook %s video: %w", candidate.QualityLabel, err)

			continue
		}

		if int64(len(videoBytes)) > facebookMaxUploadBytes {
			compressedBytes, compressedMIME, compressedFilename, compressErr := client.compressVideo(
				ctx,
				videoBytes,
				filename,
			)
			if compressErr == nil && len(compressedBytes) > 0 {
				videoBytes = compressedBytes

				if compressedMIME != "" {
					mimeType = compressedMIME
				}

				if compressedFilename != "" {
					filename = compressedFilename
				}
			} else if compressErr != nil {
				logWarn(
					"compress facebook video with autocompressor",
					compressErr,
					"url",
					normalizedURL,
				)
			}
		}

		return facebookVideoContent{
			ResolvedURL: normalizedURL,
			DownloadURL: downloadURL,
			MediaPart: contentPart{
				messageTypeKey:       contentTypeVideoData,
				contentFieldBytes:    videoBytes,
				contentFieldMIMEType: mimeType,
				contentFieldFilename: filename,
			},
		}, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("find facebook download url: %w", os.ErrInvalid)
	}

	return facebookVideoContent{}, lastErr
}

func (client facebookClient) fetchFBDownloaderDownloadCandidates(
	ctx context.Context,
	facebookURL string,
) ([]facebookDownloadCandidate, error) {
	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf(facebookRequestContextErrorFormat, err)
	}

	formValues := url.Values{
		"q":  {facebookURL},
		"vt": {"home"},
	}

	httpRequest, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		client.fbDownloaderAjaxURL,
		strings.NewReader(formValues.Encode()),
	)
	if err != nil {
		return nil, fmt.Errorf("create fbdownloader request: %w", err)
	}

	httpRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	httpRequest.Header.Set("User-Agent", facebookDownloadUserAgent)
	httpRequest.Header.Set("X-Requested-With", "XMLHttpRequest")

	referer, origin := facebookDownloadHeaders(client.fbDownloaderAjaxURL)
	if referer != "" {
		httpRequest.Header.Set("Referer", referer)
	}

	if origin != "" {
		httpRequest.Header.Set("Origin", origin)
	}

	httpResponse, err := client.httpClient.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("send fbdownloader request: %w", err)
	}

	defer func() {
		_ = httpResponse.Body.Close()
	}()

	responseBody, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return nil, fmt.Errorf("read fbdownloader response: %w", err)
	}

	if httpResponse.StatusCode < http.StatusOK || httpResponse.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf(
			"fbdownloader request failed with status %d: %s: %w",
			httpResponse.StatusCode,
			strings.TrimSpace(string(responseBody)),
			os.ErrInvalid,
		)
	}

	err = ctx.Err()
	if err != nil {
		return nil, fmt.Errorf(facebookRequestContextErrorFormat, err)
	}

	return parseFBDownloaderDownloadCandidates(client.fbDownloaderAjaxURL, responseBody)
}

func parseFBDownloaderDownloadCandidates(
	baseURL string,
	responseBody []byte,
) ([]facebookDownloadCandidate, error) {
	trimmed := strings.TrimSpace(string(responseBody))
	if trimmed == "" {
		return nil, fmt.Errorf("empty fbdownloader response: %w", os.ErrInvalid)
	}

	var payload struct {
		Status  string `json:"status"`
		Data    string `json:"data"`
		Message string `json:"mess"`
	}

	err := json.Unmarshal(responseBody, &payload)
	if err != nil {
		return nil, fmt.Errorf("decode fbdownloader response: %w", err)
	}

	if strings.TrimSpace(payload.Data) == "" {
		message := strings.TrimSpace(payload.Message)
		if message == "" {
			message = trimmed
		}

		return nil, fmt.Errorf("fbdownloader response failed: %s: %w", message, os.ErrInvalid)
	}

	document, err := parseFacebookDownloadDocument(payload.Data, "parse fbdownloader result html")
	if err != nil {
		return nil, err
	}

	downloadCandidates := collectFacebookDownloadCandidates(
		document,
		func(node *html.Node) (facebookDownloadCandidate, bool) {
			if node.Type != html.ElementNode || node.DataAtom != atom.Tr {
				return emptyFacebookDownloadCandidate(), false
			}

			return extractFBDownloaderDownloadCandidate(baseURL, node)
		},
	)
	if len(downloadCandidates) == 0 {
		message := strings.TrimSpace(payload.Message)
		if message == "" {
			message = "no direct mp4 download links"
		}

		return nil, fmt.Errorf("fbdownloader response did not include video downloads: %s: %w", message, os.ErrInvalid)
	}

	sortFacebookDownloadCandidates(downloadCandidates)

	return downloadCandidates, nil
}

func extractFBDownloaderDownloadCandidate(
	baseURL string,
	row *html.Node,
) (facebookDownloadCandidate, bool) {
	var qualityLabel string

	var directURL string

	var walk func(*html.Node)

	walk = func(node *html.Node) {
		if node == nil {
			return
		}

		if node.Type == html.ElementNode && node.DataAtom == atom.Td && hasHTMLClass(node, "video-quality") {
			qualityLabel = strings.TrimSpace(nodeTextContent(node))
		}

		if node.Type == html.ElementNode && node.DataAtom == atom.A {
			href := strings.TrimSpace(htmlAttribute(node, "href"))
			if href != "" && !strings.HasPrefix(href, "#") && directURL == "" {
				directURL = resolveFacebookDownloadURL(baseURL, html.UnescapeString(href))
			}
		}

		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}

	walk(row)

	if strings.TrimSpace(directURL) == "" || strings.Contains(strings.ToLower(qualityLabel), "kbps") {
		return emptyFacebookDownloadCandidate(), false
	}

	return facebookDownloadCandidate{
		QualityLabel: qualityLabel,
		Score:        facebookDownloadQualityScore(qualityLabel),
		DirectURL:    strings.TrimSpace(directURL),
	}, true
}

func (client facebookClient) fetchFGetDownloadCandidates(
	ctx context.Context,
	facebookURL string,
) ([]facebookDownloadCandidate, error) {
	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf(facebookRequestContextErrorFormat, err)
	}

	formValues := url.Values{
		"id":     {facebookURL},
		"locale": {facebookFGetLocale},
	}

	httpResponse, err := client.scraper.Post(
		client.fgetProcessURL,
		"application/x-www-form-urlencoded; charset=UTF-8",
		strings.NewReader(formValues.Encode()),
	)
	if err != nil {
		return nil, fmt.Errorf("send fget request: %w", err)
	}

	defer func() {
		_ = httpResponse.Body.Close()
	}()

	responseBody, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return nil, fmt.Errorf("read fget response: %w", err)
	}

	if httpResponse.StatusCode < http.StatusOK || httpResponse.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf(
			"fget request failed with status %d: %s: %w",
			httpResponse.StatusCode,
			strings.TrimSpace(string(responseBody)),
			os.ErrInvalid,
		)
	}

	err = ctx.Err()
	if err != nil {
		return nil, fmt.Errorf(facebookRequestContextErrorFormat, err)
	}

	return parseFGetDownloadCandidates(
		client.fgetProcessURL,
		httpResponse.Header.Get("Hx-Trigger"),
		responseBody,
	)
}

func parseFGetDownloadCandidates(
	baseURL, responseTrigger string,
	responseBody []byte,
) ([]facebookDownloadCandidate, error) {
	trimmedResponseBody, err := normalizedFGetResponseBody(responseBody)
	if err != nil {
		return nil, err
	}

	document, err := parseFacebookDownloadDocument(trimmedResponseBody, "parse fget result html")
	if err != nil {
		return nil, err
	}

	downloadCandidates := collectFacebookDownloadCandidates(
		document,
		func(node *html.Node) (facebookDownloadCandidate, bool) {
			if node.Type != html.ElementNode || node.DataAtom != atom.A {
				return emptyFacebookDownloadCandidate(), false
			}

			return extractFGetAnchorCandidate(baseURL, node)
		},
	)
	if len(downloadCandidates) == 0 {
		message := fgetDownloadErrorMessage(document, responseTrigger, trimmedResponseBody)

		return nil, fmt.Errorf("fget response did not include video downloads: %s: %w", message, os.ErrInvalid)
	}

	sortFacebookDownloadCandidates(downloadCandidates)

	return downloadCandidates, nil
}

func extractFGetAnchorCandidate(
	baseURL string,
	anchor *html.Node,
) (facebookDownloadCandidate, bool) {
	if !hasHTMLClass(anchor, "download-result") || hasHTMLClass(anchor, "mp3") {
		return emptyFacebookDownloadCandidate(), false
	}

	href := strings.TrimSpace(htmlAttribute(anchor, "href"))
	if href == "" {
		return emptyFacebookDownloadCandidate(), false
	}

	qualityLabel := "SD"
	if hasHTMLClass(anchor, "hd") {
		qualityLabel = "HD"
	}

	return facebookDownloadCandidate{
		QualityLabel: qualityLabel,
		Score:        facebookDownloadQualityScore(qualityLabel),
		DirectURL:    resolveFacebookDownloadURL(baseURL, html.UnescapeString(href)),
	}, true
}

func normalizedFGetResponseBody(responseBody []byte) (string, error) {
	trimmedResponseBody := strings.TrimSpace(string(responseBody))
	if trimmedResponseBody == "" {
		return "", fmt.Errorf("empty fget response: %w", os.ErrInvalid)
	}

	if strings.HasPrefix(trimmedResponseBody, "{") {
		var response struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}

		err := json.Unmarshal(responseBody, &response)
		if err != nil {
			return "", fmt.Errorf("decode fget response: %w", err)
		}

		message := strings.TrimSpace(response.Message)
		if message == "" {
			message = strings.TrimSpace(response.Error)
		}

		if message == "" {
			message = trimmedResponseBody
		}

		return "", fmt.Errorf("fget response failed: %s: %w", message, os.ErrInvalid)
	}

	return trimmedResponseBody, nil
}

func parseFacebookDownloadDocument(responseText, context string) (*html.Node, error) {
	document, err := html.Parse(strings.NewReader("<html><body>" + responseText + "</body></html>"))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", context, err)
	}

	return document, nil
}

func collectFacebookDownloadCandidates(
	document *html.Node,
	extractCandidate func(*html.Node) (facebookDownloadCandidate, bool),
) []facebookDownloadCandidate {
	downloadCandidates := make([]facebookDownloadCandidate, 0, facebookDownloadCandidateCapacity)

	var walk func(*html.Node)

	walk = func(node *html.Node) {
		if node == nil {
			return
		}

		candidate, ok := extractCandidate(node)
		if ok {
			downloadCandidates = append(downloadCandidates, candidate)
		}

		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}

	walk(document)

	return downloadCandidates
}

func sortFacebookDownloadCandidates(downloadCandidates []facebookDownloadCandidate) {
	sort.SliceStable(downloadCandidates, func(leftIndex, rightIndex int) bool {
		leftCandidate := downloadCandidates[leftIndex]
		rightCandidate := downloadCandidates[rightIndex]

		if leftCandidate.Score != rightCandidate.Score {
			return leftCandidate.Score > rightCandidate.Score
		}

		return strings.Compare(leftCandidate.QualityLabel, rightCandidate.QualityLabel) < 0
	})
}

func fgetDownloadErrorMessage(document *html.Node, responseTrigger string, responseBody string) string {
	message := strings.TrimSpace(findFGetErrorMessage(document))
	if message == "" {
		message = strings.TrimSpace(responseTrigger)
	}

	if message == "" {
		message = strings.TrimSpace(responseBody)
	}

	return message
}

func emptyFacebookDownloadCandidate() facebookDownloadCandidate {
	return facebookDownloadCandidate{
		QualityLabel: "",
		Score:        0,
		DirectURL:    "",
	}
}

func findFGetErrorMessage(document *html.Node) string {
	if document == nil {
		return ""
	}

	var walk func(*html.Node) string

	walk = func(node *html.Node) string {
		if node == nil {
			return ""
		}

		if node.Type == html.ElementNode && hasHTMLClass(node, "result-error") {
			return strings.TrimSpace(nodeTextContent(node))
		}

		if node.Type == html.ElementNode && hasHTMLClass(node, "result-login") {
			return strings.TrimSpace(nodeTextContent(node))
		}

		if node.Type == html.ElementNode && node.DataAtom == atom.H2 {
			text := strings.TrimSpace(nodeTextContent(node))
			if text != "" {
				return text
			}
		}

		for child := node.FirstChild; child != nil; child = child.NextSibling {
			text := walk(child)
			if text != "" {
				return text
			}
		}

		return ""
	}

	return walk(document)
}

func facebookDownloadQualityScore(qualityLabel string) int {
	normalizedQuality := strings.TrimSpace(qualityLabel)
	if normalizedQuality == "" {
		return 0
	}

	qualityMatch := facebookQualityRegexp.FindStringSubmatch(normalizedQuality)
	if len(qualityMatch) > 1 {
		qualityScore, err := strconv.Atoi(strings.TrimSpace(qualityMatch[1]))
		if err == nil {
			return qualityScore
		}
	}

	switch {
	case strings.Contains(strings.ToLower(normalizedQuality), "hd"):
		return facebookDefaultHDQualityScore
	case strings.Contains(strings.ToLower(normalizedQuality), "sd"):
		return facebookDefaultSDQualityScore
	default:
		return 0
	}
}

func resolveFacebookDownloadURL(pageURL, rawURL string) string {
	trimmedURL := strings.TrimSpace(rawURL)
	if trimmedURL == "" {
		return ""
	}

	baseURL, err := url.Parse(pageURL)
	if err != nil {
		return trimmedURL
	}

	relativeURL, err := url.Parse(trimmedURL)
	if err != nil {
		return trimmedURL
	}

	return baseURL.ResolveReference(relativeURL).String()
}

func facebookDownloadHeaders(processURL string) (string, string) {
	parsedURL, err := url.Parse(strings.TrimSpace(processURL))
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return "", ""
	}

	originURL := parsedURL.Scheme + "://" + parsedURL.Host

	return originURL + "/", originURL
}

func (client facebookClient) compressVideo(
	ctx context.Context,
	videoBytes []byte,
	filename string,
) ([]byte, string, string, error) {
	return compressVideoViaAutocompressor(
		ctx,
		client.httpClient,
		client.compressorURL,
		client.pollInterval,
		videoBytes,
		filename,
		facebookDefaultFilename,
	)
}

func (client facebookClient) downloadVideo(
	ctx context.Context,
	downloadURL string,
	sourceURL string,
	providerURL string,
) ([]byte, string, string, error) {
	httpRequest, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		downloadURL,
		nil,
	)
	if err != nil {
		return nil, "", "", fmt.Errorf("create facebook video request: %w", err)
	}

	httpRequest.Header.Set("User-Agent", facebookDownloadUserAgent)

	referer, origin := facebookDownloadHeaders(providerURL)
	if referer != "" {
		httpRequest.Header.Set("Referer", referer)
	}

	if origin != "" {
		httpRequest.Header.Set("Origin", origin)
	}

	httpResponse, err := client.httpClient.Do(httpRequest)
	if err != nil {
		return nil, "", "", fmt.Errorf("send facebook video request: %w", err)
	}

	defer func() {
		_ = httpResponse.Body.Close()
	}()

	videoBytes, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return nil, "", "", fmt.Errorf("read facebook video response: %w", err)
	}

	if httpResponse.StatusCode < http.StatusOK || httpResponse.StatusCode >= http.StatusMultipleChoices {
		return nil, "", "", fmt.Errorf(
			"facebook video request failed with status %d: %s: %w",
			httpResponse.StatusCode,
			strings.TrimSpace(string(videoBytes)),
			os.ErrInvalid,
		)
	}

	if len(videoBytes) == 0 {
		return nil, "", "", fmt.Errorf("empty facebook video response: %w", os.ErrInvalid)
	}

	mimeType := normalizedFacebookMIMEType(httpResponse.Header.Get("Content-Type"))
	filename := facebookFilename(
		sourceURL,
		httpResponse.Header.Get("Content-Disposition"),
	)

	return videoBytes, mimeType, filename, nil
}

func normalizedFacebookMIMEType(contentType string) string {
	trimmedContentType := strings.TrimSpace(contentType)
	if trimmedContentType == "" {
		return facebookDefaultMIMEType
	}

	mediaType, _, err := mime.ParseMediaType(trimmedContentType)
	if err != nil {
		return facebookDefaultMIMEType
	}

	if strings.TrimSpace(mediaType) == "" {
		return facebookDefaultMIMEType
	}

	if strings.EqualFold(mediaType, "application/octet-stream") {
		return facebookDefaultMIMEType
	}

	return mediaType
}

func facebookFilename(sourceURL, contentDisposition string) string {
	trimmedContentDisposition := strings.TrimSpace(contentDisposition)
	if trimmedContentDisposition != "" {
		_, params, err := mime.ParseMediaType(trimmedContentDisposition)
		if err == nil {
			filename := strings.TrimSpace(params["filename"])
			if filename != "" {
				return filename
			}
		}
	}

	videoID := facebookVideoIdentifier(sourceURL)
	if videoID != "" {
		return facebookFilenamePrefix + videoID + ".mp4"
	}

	return facebookDefaultFilename
}

func facebookVideoIdentifier(rawURL string) string {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}

	queryID := facebookFileStem(parsedURL.Query().Get("v"))
	if queryID != "" {
		return queryID
	}

	trimmedPath := strings.Trim(parsedURL.Path, "/")
	if trimmedPath == "" {
		return ""
	}

	segments := strings.Split(trimmedPath, "/")
	for _, segment := range slices.Backward(segments) {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}

		switch strings.ToLower(segment) {
		case "reel", "watch", "videos", "posts", "share", "v", "story", "stories":
			continue
		}

		return facebookFileStem(segment)
	}

	return ""
}

func facebookFileStem(value string) string {
	sanitizedValue := facebookFilenameRegexp.ReplaceAllString(strings.TrimSpace(value), "_")
	sanitizedValue = strings.Trim(sanitizedValue, "_")

	return sanitizedValue
}

func (instance *bot) replyWithFacebookVideos(
	ctx context.Context,
	message *discordgo.Message,
) {
	if instance == nil || instance.session == nil || instance.facebook == nil || message == nil {
		return
	}

	facebookURLs := extractFacebookURLs(message.Content)
	if len(facebookURLs) == 0 {
		return
	}

	stopTyping := instance.startTyping(ctx, message.ChannelID)
	defer stopTyping()

	videoContents, _ := fetchDownloadedVideos(
		ctx,
		facebookURLs,
		func(fetchCtx context.Context, rawURL string) (facebookVideoContent, error) {
			return instance.facebook.fetch(fetchCtx, rawURL)
		},
		"fetch facebook video reply",
		facebookWarningText,
	)
	if len(videoContents) == 0 {
		return
	}

	files, fallbackLinks, deliverableContents := facebookVideoReplyAttachments(videoContents)
	if len(files) == 0 && len(fallbackLinks) == 0 {
		return
	}

	send := newReplyMessage(message)
	send.Files = files
	send.Content = strings.Join(fallbackLinks, "\n")

	sentMessage, err := instance.session.ChannelMessageSendComplex(message.ChannelID, send)
	if err != nil {
		logWarn(
			"send facebook video reply",
			err,
			"channel_id",
			message.ChannelID,
			"message_id",
			message.ID,
		)

		return
	}

	instance.cacheDownloadedVideoReply(
		sentMessage,
		message,
		downloadedVideoMediaParts(deliverableContents),
	)
}

func facebookVideoReplyAttachments(
	videoContents []facebookVideoContent,
) ([]*discordgo.File, []string, []facebookVideoContent) {
	files := make([]*discordgo.File, 0, min(len(videoContents), facebookMaxReplyAttachments))
	fallbackLinks := make([]string, 0)
	deliverableContents := make([]facebookVideoContent, 0, len(videoContents))

	for _, videoContent := range videoContents {
		if len(files) >= facebookMaxReplyAttachments {
			fallbackLink := videoContent.downloadURL()
			if fallbackLink != "" {
				fallbackLinks = append(fallbackLinks, fallbackLink)
				deliverableContents = append(deliverableContents, videoContent)
			} else {
				logWarn(
					"facebook video exceeds attachment limit without download url",
					os.ErrInvalid,
					"url",
					videoContent.resolvedURL(),
				)
			}

			continue
		}

		file, fallbackLink := facebookVideoMediaFile(videoContent)
		if file != nil {
			files = append(files, file)
			deliverableContents = append(deliverableContents, videoContent)
		}

		if fallbackLink != "" {
			fallbackLinks = append(fallbackLinks, fallbackLink)
			deliverableContents = append(deliverableContents, videoContent)
		}

		if file == nil && fallbackLink == "" {
			logWarn(
				"facebook video has no uploadable bytes or download url",
				os.ErrInvalid,
				"url",
				videoContent.resolvedURL(),
			)
		}
	}

	return files, fallbackLinks, deliverableContents
}

func facebookVideoMediaFile(videoContent facebookVideoContent) (*discordgo.File, string) {
	part := videoContent.mediaPart()

	videoBytes, ok := part[contentFieldBytes].([]byte)
	if !ok || len(videoBytes) == 0 {
		return nil, videoContent.downloadURL()
	}

	if int64(len(videoBytes)) > facebookMaxUploadBytes {
		return nil, videoContent.downloadURL()
	}

	filename, _ := part[contentFieldFilename].(string)
	if strings.TrimSpace(filename) == "" {
		filename = facebookDefaultFilename
	}

	mimeType, _ := part[contentFieldMIMEType].(string)
	if strings.TrimSpace(mimeType) == "" {
		mimeType = facebookDefaultMIMEType
	}

	return &discordgo.File{
		Name:        filename,
		ContentType: mimeType,
		Reader:      bytes.NewReader(videoBytes),
	}, ""
}

func (content facebookVideoContent) downloadURL() string {
	return strings.TrimSpace(content.DownloadURL)
}
