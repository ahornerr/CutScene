package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LukeHagar/plexgo"
	"github.com/LukeHagar/plexgo/models/components"
	"github.com/LukeHagar/plexgo/models/operations"
)

// subtitleCache is a bounded LRU cache with TTL expiry for subtitle entries.
type subtitleCache struct {
	mu      sync.Mutex
	max     int
	m       map[subtitleCacheEntryKey][]SubtitleEntry
	order   []subtitleCacheEntryKey
	expires map[subtitleCacheEntryKey]time.Time
}

type subtitleCacheEntryKey struct {
	key      subtitleCacheKey
	callerID string
}

func newSubtitleCache(max int) *subtitleCache {
	return &subtitleCache{
		max:     max,
		m:       make(map[subtitleCacheEntryKey][]SubtitleEntry),
		expires: make(map[subtitleCacheEntryKey]time.Time),
	}
}

func (c *subtitleCache) get(key subtitleCacheKey) ([]SubtitleEntry, bool) {
	return c.getForCaller(key, "legacy")
}

func (c *subtitleCache) getForCaller(key subtitleCacheKey, callerID string) ([]SubtitleEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entryKey := subtitleCacheEntryKey{key: key, callerID: callerID}
	entries, ok := c.m[entryKey]
	if !ok {
		return nil, false
	}
	if expiry, hasExpiry := c.expires[entryKey]; hasExpiry && time.Now().After(expiry) {
		delete(c.m, entryKey)
		delete(c.expires, entryKey)
		c.removeFromOrderLocked(entryKey)
		return nil, false
	}
	c.promoteOrderLocked(entryKey)
	// defensive copy: prevent caller mutation from escaping
	result := make([]SubtitleEntry, len(entries))
	copy(result, entries)
	return result, true
}

func (c *subtitleCache) removeFromOrderLocked(entryKey subtitleCacheEntryKey) {
	for i, existing := range c.order {
		if existing == entryKey {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

func (c *subtitleCache) promoteOrderLocked(entryKey subtitleCacheEntryKey) {
	n := len(c.order)
	if n > 0 && c.order[n-1] == entryKey {
		return
	}
	c.removeFromOrderLocked(entryKey)
	c.order = append(c.order, entryKey)
}

func (c *subtitleCache) set(key subtitleCacheKey, entries []SubtitleEntry) {
	c.setForCaller(key, entries, "legacy")
}

func (c *subtitleCache) setForCaller(key subtitleCacheKey, entries []SubtitleEntry, callerID string) {
	const maxCueBytes = 4 << 20
	size := 0
	for _, entry := range entries {
		size += len(entry.Text) + 64
		if size > maxCueBytes {
			return
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// defensive copy
	entriesCopy := make([]SubtitleEntry, len(entries))
	copy(entriesCopy, entries)

	entryKey := subtitleCacheEntryKey{key: key, callerID: callerID}
	if _, exists := c.m[entryKey]; !exists && len(c.m) >= c.max && c.max > 0 {
		// LRU eviction: remove least-recently-used entry
		oldest := c.order[0]
		delete(c.m, oldest)
		delete(c.expires, oldest)
		c.order = c.order[1:]
	}
	c.promoteOrderLocked(entryKey)
	c.m[entryKey] = entriesCopy
	if c.expires == nil {
		c.expires = make(map[subtitleCacheEntryKey]time.Time)
	}
	c.expires[entryKey] = time.Now().Add(30 * time.Minute)
}

func (c *subtitleCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

var (
	ErrUserNotInvited = errors.New("user not invited to server")
)

// sessionContainer represents the raw Plex /status/sessions JSON response
type sessionContainer struct {
	MediaContainer struct {
		Metadata []sessionMetadata `json:"Metadata,omitempty"`
	} `json:"MediaContainer"`
}

type sessionMetadata struct {
	Title              string      `json:"title"`
	Type               string      `json:"type"`
	GrandparentTitle   *string     `json:"grandparentTitle,omitempty"`
	ParentIndex        *int        `json:"parentIndex,omitempty"`
	Index              *int        `json:"index,omitempty"`
	Year               *int        `json:"year,omitempty"`
	Thumb              *string     `json:"thumb,omitempty"`
	GrandparentThumb   *string     `json:"grandparentThumb,omitempty"`
	Key                string      `json:"key"`
	RatingKey          *string     `json:"ratingKey,omitempty"`
	Duration           *int        `json:"duration,omitempty"`
	ViewOffset         *int64      `json:"viewOffset,omitempty"`
	User               sessionUser `json:"User"`
	OwnedByCurrentUser bool        `json:"ownedByCurrentUser"`
	Player             struct {
		Title             string `json:"title"`
		UUID              string `json:"uuid"`
		MachineIdentifier string `json:"machineIdentifier"`
		State             string `json:"state"`
		Address           string `json:"address"`
	} `json:"Player"`
	Session struct {
		Key       string `json:"key"`
		Bandwidth *int64 `json:"bandwidth,omitempty"`
		Location  string `json:"location,omitempty"`
	} `json:"Session"`
	Media []sessionMedia `json:"Media,omitempty"`
}

// sessionUser accepts both forms emitted by Plex: User.id is normally a
// quoted value, but some Plex versions serialize it as a JSON number.
type sessionUser struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Thumb string `json:"thumb"`
}

func (u *sessionUser) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID    json.RawMessage `json:"id"`
		Title string          `json:"title"`
		Thumb string          `json:"thumb"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	id, err := plexNumericIDText(raw.ID)
	if err != nil {
		return fmt.Errorf("invalid session user id: %w", err)
	}
	u.ID = id
	u.Title = raw.Title
	u.Thumb = raw.Thumb
	return nil
}

type sessionMedia struct {
	ID              any           `json:"id"`
	Duration        *int          `json:"duration,omitempty"`
	Width           *int          `json:"width,omitempty"`
	Height          *int          `json:"height,omitempty"`
	Bitrate         *int          `json:"bitrate,omitempty"`
	AudioCodec      *string       `json:"audioCodec,omitempty"`
	AudioChannels   *int          `json:"audioChannels,omitempty"`
	VideoCodec      *string       `json:"videoCodec,omitempty"`
	VideoProfile    *string       `json:"videoProfile,omitempty"`
	VideoResolution *string       `json:"videoResolution,omitempty"`
	Container       *string       `json:"container,omitempty"`
	Part            []sessionPart `json:"Part,omitempty"`
}

type sessionPart struct {
	ID     any             `json:"id"`
	Key    string          `json:"key"`
	File   string          `json:"file,omitempty"`
	Size   *int64          `json:"size,omitempty"`
	Stream []sessionStream `json:"Stream,omitempty"`
}

type sessionStream struct {
	ID           interface{} `json:"id"`
	Type         int         `json:"type"`
	Codec        string      `json:"codec"`
	Index        *int        `json:"index,omitempty"`
	Channels     *int        `json:"channels,omitempty"`
	Language     *string     `json:"language,omitempty"`
	LanguageCode *string     `json:"languageCode,omitempty"`
	Bitrate      *int        `json:"bitrate,omitempty"`
	Default      *bool       `json:"default,omitempty"`
	Forced       *bool       `json:"forced,omitempty"`
}

type Application struct {
	config                             Config
	plexAdmin                          *plexgo.PlexAPI
	plexUser                           *plexgo.PlexAPI
	plexTv                             *PlexTV
	plexResources                      *PlexResourceResolver
	mediaProxy                         *plexCapabilityProxy
	sharedCorpus                       bool
	machineIdentifier                  string
	ownerEmail                         string
	ownerUUID                          string
	subtitleCache                      *subtitleCache
	subtitleDiskCache                  *subtitleDiskCache
	subtitleFlights                    subtitleFlightGroup
	ffmpegLimiter                      *ffmpegLimiter
	subtitleExtractLimiter             *ffmpegLimiter
	subtitleBulkGate                   chan struct{}
	renderJobs                         *renderJobManager
	clipStore                          *clipStore
	lifetime                           context.Context
	cancelLifetime                     context.CancelFunc
	closeOnce                          sync.Once
	closeErr                           error
	subtitleSearch                     *subtitleSearchStore
	subtitleJobs                       *subtitleIndexJobManager
	subtitleSearchIndexMigrationCancel context.CancelFunc
	subtitleSearchIndexMigrationWait   sync.WaitGroup
}

func NewApplication(config Config) (*Application, error) {
	config.Ffmpeg.Concurrency = normalizeFFmpegConcurrency(config.Ffmpeg.Concurrency)
	bulkGateCapacity := config.Ffmpeg.Concurrency - 1
	if bulkGateCapacity < 1 {
		bulkGateCapacity = 1
	}
	lifetime, cancelLifetime := context.WithCancel(context.Background())
	app := &Application{
		config: config,
		plexTv: NewPlexTV(config.Plex.Token),
		plexAdmin: plexgo.New(
			plexgo.WithServerURL(config.Plex.Host),
			plexgo.WithSecurity(config.Plex.Token),
		),
		subtitleCache:          newSubtitleCache(128),
		subtitleDiskCache:      newSubtitleDiskCache(durableStorageRoot(config), defaultSubtitleDiskCacheMaxEntries),
		ffmpegLimiter:          newFFmpegLimiter(config.Ffmpeg.Concurrency),
		subtitleExtractLimiter: newFFmpegLimiter(normalizeSubtitleExtractConcurrency(config.Ffmpeg.Concurrency)),
		subtitleBulkGate:       make(chan struct{}, bulkGateCapacity),
		lifetime:               lifetime,
		cancelLifetime:         cancelLifetime,
		sharedCorpus:           config.SemanticSearch.SharedCorpus,
	}
	resolver, resolverErr := NewPlexResourceResolver(config.Plex.Host)
	if resolverErr != nil {
		cancelLifetime()
		return nil, resolverErr
	}
	app.plexResources = resolver
	app.mediaProxy, resolverErr = newPlexCapabilityProxy(resolver)
	if resolverErr != nil {
		cancelLifetime()
		return nil, resolverErr
	}
	initialized := false
	defer func() {
		if !initialized {
			_ = app.Close()
		}
	}()

	app.subtitleJobs = newSubtitleIndexJobManager(app)
	if config.SemanticSearch.Enabled {
		searchCtx, cancelSearch := context.WithTimeout(context.Background(), 15*time.Second)
		searchStore, searchErr := newSubtitleSearchStore(searchCtx, config.SemanticSearch)
		cancelSearch()
		if searchErr != nil {
			return nil, searchErr
		}
		app.subtitleSearch = searchStore
	}

	identity, err := app.plexAdmin.General.GetIdentity(context.Background())
	if err != nil {
		return nil, fmt.Errorf("could not get server identity: %w", err)
	}
	if identity == nil || identity.Object == nil || identity.Object.MediaContainer == nil || identity.Object.MediaContainer.MachineIdentifier == nil || strings.TrimSpace(*identity.Object.MediaContainer.MachineIdentifier) == "" {
		return nil, errors.New("could not get server identity: missing machine identifier")
	}

	app.machineIdentifier = *identity.Object.MediaContainer.MachineIdentifier
	// Admin-scoped discovery seeds the resolver's trusted HTTPS intersection.
	// Discovery failure is intentionally non-fatal: the configured origin
	// remains usable, while untrusted advertised alternatives remain rejected.
	if err := app.plexResources.DiscoverTrustedOrigins(context.Background(), config.Plex.Token, app.machineIdentifier); err != nil {
		log.Printf("Plex trusted-origin discovery unavailable: %s", redactedDiagnostic(err))
	}

	if config.SemanticSearch.Enabled {
		if err := app.subtitleJobs.recoverPersistedJobs(); err != nil {
			return nil, err
		}
	}

	tokenDetails, err := app.plexAdmin.Authentication.GetTokenDetails(context.Background(), operations.GetTokenDetailsRequest{})
	if err != nil {
		return nil, fmt.Errorf("could not get token details: %w", err)
	}
	if tokenDetails == nil || tokenDetails.UserPlexAccount == nil {
		return nil, errors.New("could not get token details: missing user account")
	}

	app.ownerEmail = tokenDetails.UserPlexAccount.Email
	app.ownerUUID = tokenDetails.UserPlexAccount.UUID

	// TODO: If configured, ignore auth from context and just use the configured token for all requests
	app.plexUser = plexgo.New(
		plexgo.WithServerURL(config.Plex.Host),
		plexgo.WithSecuritySource(app.plexSecurityUserToken),
		plexgo.WithClient(callerPlexHTTPClient),
	)

	app.clipStore, err = newClipStore(durableStorageRoot(config), config.Storage.Database)
	if err != nil {
		return nil, fmt.Errorf("could not initialize clip storage: %w", err)
	}
	app.renderJobs, err = newRenderJobManagerWithContextAndPromotion(app.lifetime, renderRoot, app.executeRenderSpec, func(job *renderJob, outputPath string) error {
		artworkContext, cancelArtwork := context.WithTimeout(app.lifetime, 30*time.Second)
		defer cancelArtwork()
		var artworkPath, artworkMIME string
		var artworkErr error
		if job.spec.CallerScoped {
			access, ok := app.renderJobs.callerLease(job.id)
			if !ok {
				return newRenderStageFailure("artwork", "source_unavailable", errors.New("caller render lease is unavailable"))
			}
			artworkPath, artworkMIME, artworkErr = app.fetchClipArtworkWithAccess(artworkContext, job.spec.ThumbnailURL, access)
		} else {
			artworkPath, artworkMIME, artworkErr = app.fetchClipArtworkWithToken(artworkContext, job.spec.ThumbnailURL, app.config.Plex.Token)
		}
		if artworkErr != nil {
			log.Printf("clip artwork snapshot unavailable: %s", redactedDiagnostic(artworkErr))
		}
		if artworkPath != "" {
			defer os.Remove(artworkPath)
		}
		clip, promoteErr := app.clipStore.promoteWithArtwork(job.spec, outputPath, artworkPath, artworkMIME)
		if promoteErr != nil {
			return newRenderStageFailure("storage", "storage_full", promoteErr)
		}
		job.mu.Lock()
		job.clipID = clip.ID
		job.shareURL = clipShareURLForDomain(config.API.Domain, clip.ShareToken)
		job.mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("could not initialize render jobs: %w", err)
	}
	if app.subtitleSearch != nil {
		app.startSubtitleSearchIndexMigration()
	}

	initialized = true
	return app, nil
}

// Close stops background render workers and the retention loop. It is safe to
// call more than once and gives in-flight FFmpeg work a cancellation signal.
func (a *Application) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		a.stopWork()
		if a.subtitleSearchIndexMigrationCancel != nil {
			a.subtitleSearchIndexMigrationCancel()
			a.subtitleSearchIndexMigrationWait.Wait()
		}
		if a.clipStore != nil {
			if err := a.clipStore.close(); err != nil {
				a.closeErr = err
				log.Printf("clip storage close failed: %s", redactedDiagnostic(err))
			}
		}
		if a.subtitleSearch != nil {
			a.subtitleSearch.close()
		}
		if a.subtitleJobs != nil {
			a.subtitleJobs.cancel()
		}
		if a.mediaProxy != nil {
			if err := a.mediaProxy.Close(); err != nil && a.closeErr == nil {
				a.closeErr = err
			}
		}
	})
	return a.closeErr
}

func (a *Application) startSubtitleSearchIndexMigration() {
	if a == nil || a.subtitleSearch == nil || a.lifetime == nil {
		return
	}
	migrationContext, cancel := context.WithCancel(a.lifetime)
	a.subtitleSearchIndexMigrationCancel = cancel
	a.subtitleSearchIndexMigrationWait.Add(1)
	go func() {
		defer a.subtitleSearchIndexMigrationWait.Done()
		if err := migrateSubtitleSearchIndexes(migrationContext, a.subtitleSearch.pool); err != nil && migrationContext.Err() == nil {
			log.Printf("subtitle search index migration unavailable: %s", redactedDiagnostic(err))
		}
	}()
}

const maxClipArtworkBytes int64 = 8 << 20

func (a *Application) fetchClipArtwork(ctx context.Context, artworkPath string) (string, string, error) {
	return a.fetchClipArtworkWithToken(ctx, artworkPath, a.config.Plex.Token)
}

func (a *Application) fetchClipArtworkWithAccess(ctx context.Context, artworkPath string, access *PlexAccess) (string, string, error) {
	if access == nil || a.plexResources == nil {
		return "", "", errors.New("caller Plex access is unavailable")
	}
	parsed, err := url.Parse(artworkPath)
	if err != nil || parsed.User != nil || parsed.IsAbs() || !strings.HasPrefix(parsed.Path, "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", errors.New("artwork path is invalid")
	}
	request, err := newPlexRequest(ctx, access, http.MethodGet, parsed.Path)
	if err != nil {
		return "", "", err
	}
	response, err := a.plexResources.DoPlexRequest(ctx, access, request)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", "", fmt.Errorf("artwork returned status %d", response.StatusCode)
	}
	contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil {
		return "", "", errors.New("artwork response has invalid content type")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxClipArtworkBytes+1))
	if err != nil || int64(len(data)) == 0 || int64(len(data)) > maxClipArtworkBytes {
		if err != nil {
			return "", "", err
		}
		return "", "", errors.New("artwork response is empty or too large")
	}
	if err := validateRasterArtwork(contentType, data); err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp("", "cutscene-artwork-*")
	if err != nil {
		return "", "", err
	}
	path := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(path)
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(path)
		return "", "", err
	}
	return path, contentType, nil
}

func (a *Application) fetchClipArtworkWithToken(ctx context.Context, artworkPath, token string) (string, string, error) {
	if strings.TrimSpace(artworkPath) == "" {
		return "", "", nil
	}
	base, err := url.Parse(a.config.Plex.Host)
	if err != nil {
		return "", "", err
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil {
		return "", "", errors.New("configured Plex origin is invalid")
	}
	if strings.HasPrefix(artworkPath, "//") {
		return "", "", errors.New("scheme-relative artwork URL is not allowed")
	}
	parsed, err := url.Parse(artworkPath)
	if err != nil {
		return "", "", err
	}
	if parsed.User != nil {
		return "", "", errors.New("artwork URL userinfo is not allowed")
	}
	if !parsed.IsAbs() && !strings.HasPrefix(parsed.Path, "/") {
		return "", "", errors.New("artwork URL must be an absolute Plex path")
	}
	if parsed.IsAbs() && (!strings.EqualFold(parsed.Scheme, base.Scheme) || !strings.EqualFold(parsed.Host, base.Host)) {
		return "", "", errors.New("clip artwork is not hosted by configured Plex")
	}
	if !parsed.IsAbs() {
		parsed = base.ResolveReference(parsed)
	}
	if parsed.User != nil || !strings.EqualFold(parsed.Scheme, base.Scheme) || !strings.EqualFold(parsed.Host, base.Host) {
		return "", "", errors.New("clip artwork origin is not the configured Plex origin")
	}
	query := parsed.Query()
	query.Set("X-Plex-Token", token)
	parsed.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", "", err
	}
	client := &http.Client{CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return nil
		}
		previous := via[0].URL
		if next.URL.User != nil || !strings.EqualFold(next.URL.Scheme, previous.Scheme) || !strings.EqualFold(next.URL.Host, previous.Host) {
			return errors.New("artwork redirect leaves configured Plex origin")
		}
		return nil
	}}
	response, err := client.Do(request)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", "", fmt.Errorf("artwork returned status %d", response.StatusCode)
	}
	contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil {
		return "", "", errors.New("artwork response has invalid content type")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxClipArtworkBytes+1))
	if err != nil || int64(len(data)) == 0 || int64(len(data)) > maxClipArtworkBytes {
		if err != nil {
			return "", "", err
		}
		return "", "", errors.New("artwork response is empty or too large")
	}
	if err := validateRasterArtwork(contentType, data); err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp("", "cutscene-artwork-*")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmp.Name()
	count, copyErr := io.Copy(tmp, bytes.NewReader(data))
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil || count == 0 || count > maxClipArtworkBytes {
		_ = os.Remove(tmpPath)
		if copyErr != nil {
			return "", "", copyErr
		}
		if closeErr != nil {
			return "", "", closeErr
		}
		return "", "", errors.New("artwork response is empty or too large")
	}
	return tmpPath, contentType, nil
}

func validateRasterArtwork(contentType string, data []byte) error {
	switch strings.ToLower(contentType) {
	case "image/jpeg", "image/png", "image/gif":
		_, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || format == "" {
			return errors.New("artwork bytes are not a valid raster image")
		}
		return nil
	case "image/webp":
		if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
			return errors.New("artwork bytes are not a valid WebP image")
		}
		return nil
	default:
		return errors.New("artwork response is not an allowed raster image")
	}
}

// stopWork cancels request-scoped background work without closing durable
// storage. API shutdown uses this before draining HTTP handlers so handlers
// can finish their SQLite/file operations safely.
func (a *Application) stopWork() {
	if a == nil {
		return
	}
	if a.cancelLifetime != nil {
		a.cancelLifetime()
	}
	if a.renderJobs != nil {
		a.renderJobs.stopAndWait()
	}
}

func normalizeOwnerIdentity(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// isServerOwner is the single administrator invariant. Plex account UUID is
// stable and preferred; older/test identities without UUID fall back to the
// normalized account email captured from the configured server-owner token.
func (a *Application) isServerOwner(user *User) bool {
	if a == nil || user == nil {
		return false
	}
	if ownerUUID := normalizeOwnerIdentity(a.ownerUUID); ownerUUID != "" && normalizeOwnerIdentity(user.Uuid) != "" {
		return ownerUUID == normalizeOwnerIdentity(user.Uuid)
	}
	ownerEmail := normalizeOwnerIdentity(a.ownerEmail)
	return ownerEmail != "" && ownerEmail == normalizeOwnerIdentity(user.Email)
}

func (a *Application) operationContext(parent context.Context) (context.Context, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	stopLifetime := func() {}
	if a.lifetime != nil {
		afterLifetime := context.AfterFunc(a.lifetime, cancel)
		stopLifetime = func() { afterLifetime() }
	}
	return ctx, func() {
		stopLifetime()
		cancel()
	}
}

func (a *Application) plexSecurityUserToken(ctx context.Context) (components.Security, error) {
	authToken := AuthTokenFromContext(ctx)
	if authToken == nil {
		return components.Security{}, fmt.Errorf("missing auth token")
	}

	return components.Security{
		Token: authToken,
	}, nil
}

// resolvePlexAccess binds the authenticated request identity to this
// application's configured PMS machine. The resolver itself owns the
// short-lived cache and identity probe.
func (a *Application) resolvePlexAccess(ctx context.Context) (*PlexAccess, error) {
	if a == nil || a.plexResources == nil {
		return nil, errors.New("Plex resource resolver is unavailable")
	}
	user := UserFromContext(ctx)
	token := AuthTokenFromContext(ctx)
	if user == nil || strings.TrimSpace(user.Uuid) == "" {
		return nil, errors.New("caller UUID is required")
	}
	if token == nil || strings.TrimSpace(*token) == "" {
		return nil, errors.New("Plex account token is required")
	}
	return a.plexResources.Resolve(ctx, user.Uuid, *token, a.machineIdentifier)
}

// callerPlexAccess is the compatibility boundary for caller-scoped catalog
// requests. Production HTTP requests carry a validated Plex user UUID and use
// the resolver; small in-process tests that construct an Application directly
// retain a configured-origin-only access without bypassing DoPlex.
func (a *Application) callerPlexAccess(ctx context.Context, fallbackToken string) (*PlexAccess, *PlexResourceResolver, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	token := AuthTokenFromContext(ctx)
	if token == nil || strings.TrimSpace(*token) == "" {
		token = &fallbackToken
	}
	if strings.TrimSpace(*token) == "" {
		return nil, nil, errors.New("missing auth token")
	}
	if user := UserFromContext(ctx); user != nil && strings.TrimSpace(user.Uuid) != "" && strings.TrimSpace(a.machineIdentifier) != "" && a.plexResources != nil {
		if access := PlexAccessFromContext(ctx); access != nil {
			return access, a.plexResources, nil
		}
		access, err := a.resolvePlexAccess(ctx)
		return access, a.plexResources, err
	}
	if a.plexResources == nil {
		resolver, err := NewPlexResourceResolver(a.config.Plex.Host)
		if err != nil {
			return nil, nil, err
		}
		a.plexResources = resolver
	}
	origin, err := validatePlexOrigin(a.config.Plex.Host)
	if err != nil {
		return nil, nil, err
	}
	return &PlexAccess{
		baseOrigin: origin.String(), secretToken: strings.TrimSpace(*token), accountToken: strings.TrimSpace(*token),
		callerUUID: "legacy-caller", machineIdentifier: "legacy-machine",
	}, a.plexResources, nil
}

func (a *Application) ensureMediaProxy() (*plexCapabilityProxy, error) {
	if a.mediaProxy != nil {
		return a.mediaProxy, nil
	}
	if a.plexResources == nil {
		resolver, err := NewPlexResourceResolver(a.config.Plex.Host)
		if err != nil {
			return nil, err
		}
		a.plexResources = resolver
	}
	proxy, err := newPlexCapabilityProxy(a.plexResources)
	if err != nil {
		return nil, err
	}
	a.mediaProxy = proxy
	return proxy, nil
}

// getMetadataItem keeps the access decision explicit. Library requests must
// use the token belonging to the caller; the configured administrator client
// is retained for the existing active-session path.
func (a *Application) getMetadataItem(ctx context.Context, ratingKey string, userScoped bool) (*components.Metadata, error) {
	if userScoped {
		if token := AuthTokenFromContext(ctx); token == nil || strings.TrimSpace(*token) == "" {
			return nil, errors.New("caller-scoped Plex client is unavailable")
		} else {
			return a.getCallerMetadataItem(ctx, ratingKey, "")
		}
	} else {
		if a.plexAdmin == nil {
			return nil, errors.New("Plex client is unavailable")
		}
		return a.getAdminMetadataItem(ctx, ratingKey)
	}
}

// getAdminMetadataItem keeps the historical admin behavior (a missing
// ratingKey is tolerated) while using the bounded library decoder rather than
// the generated Plex client decoder.
func (a *Application) getAdminMetadataItem(ctx context.Context, ratingKey string) (*components.Metadata, error) {
	base, err := url.Parse(a.config.Plex.Host)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil {
		return nil, errors.New("configured Plex origin is invalid")
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/library/metadata/" + url.PathEscape(ratingKey)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("X-Plex-Token", a.config.Plex.Token)
	request.Header.Set("Accept", "application/json")
	response, err := callerPlexHTTPClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("could not get Plex metadata: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &libraryHTTPError{status: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxLibraryResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("could not read Plex metadata: %w", err)
	}
	var decoded plexMetadataResponse
	if err := unmarshalPlexLibraryJSON(body, &decoded); err != nil {
		return nil, fmt.Errorf("could not decode Plex metadata: %w", err)
	}
	if decoded.MediaContainer == nil || len(decoded.MediaContainer.Metadata) == 0 {
		return nil, &sourceValidationError{message: "requested media is unavailable"}
	}
	metadata := decoded.MediaContainer.Metadata[0]
	if metadata.RatingKey != nil && *metadata.RatingKey != "" && *metadata.RatingKey != ratingKey {
		return nil, &sourceValidationError{message: "requested media is unavailable"}
	}
	return &metadata, nil
}

// GetLibrarySource resolves one caller-visible library Media/Part pair and
// reduces it to the stable LibrarySearchResult contract. The explicit IDs are
// required to keep a deep link bound to exactly the source it names.
func (a *Application) GetLibrarySource(ctx context.Context, ratingKey string, mediaID, partID int64) (LibrarySearchResult, error) {
	ratingKey, err := validateLibraryRatingKey(ratingKey)
	if err != nil {
		return LibrarySearchResult{}, err
	}
	if mediaID <= 0 {
		return LibrarySearchResult{}, errors.New("mediaId is invalid")
	}
	if partID <= 0 {
		return LibrarySearchResult{}, errors.New("partId is invalid")
	}
	token := AuthTokenFromContext(ctx)
	if token == nil || strings.TrimSpace(*token) == "" {
		return LibrarySearchResult{}, errors.New("missing auth token")
	}

	sourceCtx, cancel := context.WithTimeout(ctx, librarySearchTimeout)
	defer cancel()
	metadata, err := a.getMetadataItem(sourceCtx, ratingKey, true)
	if err != nil {
		return LibrarySearchResult{}, err
	}
	media, part, err := resolveLibraryMetadataSource(metadata, mediaID, partID)
	if err != nil {
		return LibrarySearchResult{}, err
	}
	duration, err := selectedSourceDuration(media, part)
	if err != nil {
		return LibrarySearchResult{}, err
	}
	result := librarySearchResultFromMetadata(metadata, media, part)
	// Keep the discovery formatter's title-duration fallback when the selected
	// source does not carry its own duration. In particular, a single-part
	// source may only expose duration on the top-level metadata item.
	if duration > 0 {
		result.Duration = duration
	}
	return result, nil
}

func (a *Application) plexSourceToken(ctx context.Context, userScoped bool) string {
	if userScoped {
		if token := AuthTokenFromContext(ctx); token != nil && strings.TrimSpace(*token) != "" {
			return *token
		}
	}
	return a.config.Plex.Token
}

func (a *Application) GetValidatedUser(ctx context.Context) (*User, error) {
	user, err := NewPlexTV(*AuthTokenFromContext(ctx)).getUserContext(ctx)
	if err != nil {
		return nil, err
	}

	if a.isServerOwner(user) {
		return user, nil
	}

	// Check if user is an invited user on this server
	users, err := a.plexTv.getUsersContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not get server users: %w", err)
	}

	if users.HasUser(strconv.Itoa(user.Id), a.machineIdentifier) {
		return user, nil
	}

	return nil, ErrUserNotInvited
}

func (a *Application) GetSessions(ctx context.Context) ([]sessionMetadata, error) {
	baseOrigin, err := validatePlexOrigin(a.config.Plex.Host)
	if err != nil {
		return nil, fmt.Errorf("configured Plex origin is invalid: %w", err)
	}
	sessionsURL := fmt.Sprintf("%s/status/sessions", baseOrigin.String())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sessionsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("could not create sessions request: %w", err)
	}
	req.Header.Set("X-Plex-Token", a.config.Plex.Token)
	req.Header.Set("Accept", "application/json")

	client := &http.Client{
		Timeout: librarySearchTimeout,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) == 0 {
				return nil
			}
			if !samePlexOrigin(baseOrigin, next.URL) {
				return errors.New("sessions redirect leaves configured Plex origin")
			}
			return nil
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not get sessions: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLibraryResponseBytes+1))
	if err != nil || len(body) > maxLibraryResponseBytes {
		if err != nil {
			return nil, fmt.Errorf("could not read sessions response: %w", err)
		}
		return nil, errors.New("sessions response exceeds size limit")
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sessions returned status %d: %s", resp.StatusCode, string(body))
	}

	var sessions sessionContainer
	if err := json.Unmarshal(body, &sessions); err != nil {
		return nil, fmt.Errorf("could not decode sessions: %w\nRaw response:\n%s", err, string(body))
	}

	user := UserFromContext(ctx)
	serverOwner := a.isServerOwner(user)
	for i := range sessions.MediaContainer.Metadata {
		sessions.MediaContainer.Metadata[i].OwnedByCurrentUser = sessionOwnedByCurrentUser(sessions.MediaContainer.Metadata[i], user, serverOwner)
	}

	// Non-owner users see only their own sessions
	if user != nil && !serverOwner {
		var filtered []sessionMetadata
		for _, s := range sessions.MediaContainer.Metadata {
			if sessionVisibleToCurrentUser(s, user) {
				filtered = append(filtered, s)
			}
		}
		return filtered, nil
	}

	return sessions.MediaContainer.Metadata, nil
}

func sessionOwnedByCurrentUser(session sessionMetadata, user *User, serverOwner bool) bool {
	if user == nil {
		return false
	}

	sessionUserID, err := strconv.ParseInt(session.User.ID, 10, 64)
	if err != nil {
		return false
	}

	// PMS uses local playback-profile IDs. The configured server owner's
	// profile is the stable local ID 1, not necessarily the Plex account ID.
	if serverOwner {
		return sessionUserID == 1
	}

	// A non-owner must never claim the owner's local profile. For other local
	// IDs, retain the direct numeric match as an additional positive signal.
	if sessionUserID == 1 {
		return false
	}
	if sessionUserID == int64(user.Id) {
		return true
	}

	for _, identity := range []string{user.Username, user.Title, user.Email} {
		if identity != "" && strings.EqualFold(strings.TrimSpace(session.User.Title), strings.TrimSpace(identity)) {
			return true
		}
	}

	return false
}

// sessionVisibleToCurrentUser intentionally remains ID-based. Ownership
// annotations must not change the existing non-owner access boundary.
func sessionVisibleToCurrentUser(session sessionMetadata, user *User) bool {
	if user == nil {
		return false
	}

	sessionUserID, err := strconv.ParseInt(session.User.ID, 10, 64)
	return err == nil && sessionUserID == int64(user.Id)
}

// SubtitleStream describes a subtitle track available in a media item.
type SubtitleStream struct {
	Index         int    `json:"index"` // 0-based subtitle stream index (for FFmpeg -map 0:s:N)
	EmbeddedIndex int    `json:"-"`
	Language      string `json:"language"`
	DisplayTitle  string `json:"displayTitle"`
	Codec         string `json:"codec"`
	Default       bool   `json:"default"`
	Type          string `json:"type"` // "text" or "pgs" (raster, burn-in only)
	External      bool   `json:"external"`
	LanguageCode  string `json:"languageCode,omitempty"`
}

type subtitleTrackPlan struct {
	PublicIndex   int
	EmbeddedIndex int
	Raw           components.Stream
	Stream        SubtitleStream
}

// SubtitleEntry represents a single subtitle line block with its time range and text.
type SubtitleEntry struct {
	Start int64  `json:"start"` // milliseconds from start of video
	End   int64  `json:"end"`   // milliseconds from start of video
	Text  string `json:"text"`
}

// textSubtitleCodecs are codecs that can be extracted to SRT and rendered by libass.
var textSubtitleCodecs = map[string]bool{
	"srt":      true,
	"subrip":   true,
	"ass":      true,
	"ssa":      true,
	"webvtt":   true,
	"mov_text": true,
	"text":     true,
}

func isPGSSubtitle(codec, format string) bool {
	if codec == "hdmv_pgs_subtitle" || codec == "pgssub" || codec == "pgs" || codec == "PGS" {
		return true
	}
	if format == "hdmv_pgs_subtitle" || format == "pgssub" || format == "pgs" || format == "PGS" {
		return true
	}
	return false
}

// subtitleSource is the immutable selection of one subtitle from Plex
// metadata. Index is the 0-based subtitle ordinal exposed to callers;
// EmbeddedIndex is the separate ordinal used by FFmpeg for subtitles that are
// actually present in the part. External subtitles must never use
// EmbeddedIndex or the part URL for extraction.
type subtitleSource struct {
	Index         int
	EmbeddedIndex int
	StreamKey     string
	Codec         string
	Format        string
	External      bool
	PGS           bool
}

func isExternalSubtitleStream(stream components.Stream) bool {
	if stream.StreamType != 3 || stream.Key == "" {
		return false
	}
	// Plex supplies EmbeddedInVideo for streams that are present in the part
	// even when a stream key is also available.
	return stream.EmbeddedInVideo == nil
}

func enumerateSubtitleTrackPlans(streams []components.Stream) []subtitleTrackPlan {
	plans := make([]subtitleTrackPlan, 0)
	publicIndex, embeddedIndex := 0, 0
	for _, stream := range streams {
		if stream.StreamType != 3 {
			continue
		}
		external := isExternalSubtitleStream(stream)
		format := ""
		if stream.Format != nil {
			format = *stream.Format
		}
		public := SubtitleStream{Index: publicIndex, EmbeddedIndex: -1, Codec: stream.Codec, External: external, DisplayTitle: stream.DisplayTitle}
		if stream.Language != nil {
			public.Language = *stream.Language
		}
		if stream.LanguageCode != nil {
			public.LanguageCode = *stream.LanguageCode
		}
		if stream.Default != nil {
			public.Default = *stream.Default
		}
		if !external {
			public.EmbeddedIndex = embeddedIndex
			embeddedIndex++
		}
		if textSubtitleCodecs[strings.ToLower(stream.Codec)] || textSubtitleCodecs[strings.ToLower(format)] {
			public.Type = "text"
		} else if isPGSSubtitle(stream.Codec, format) {
			public.Type = "pgs"
		}
		plans = append(plans, subtitleTrackPlan{PublicIndex: publicIndex, EmbeddedIndex: public.EmbeddedIndex, Raw: stream, Stream: public})
		publicIndex++
	}
	return plans
}

func selectSubtitleSource(streams []components.Stream, subtitleIndex int) (subtitleSource, error) {
	if subtitleIndex < 0 {
		return subtitleSource{}, fmt.Errorf("subtitle index is invalid")
	}

	for _, plan := range enumerateSubtitleTrackPlans(streams) {
		if plan.PublicIndex == subtitleIndex {
			format := ""
			if plan.Raw.Format != nil {
				format = *plan.Raw.Format
			}
			return subtitleSource{Index: plan.PublicIndex, EmbeddedIndex: plan.EmbeddedIndex, StreamKey: plan.Raw.Key, Codec: plan.Raw.Codec, Format: format, External: plan.Stream.External, PGS: plan.Stream.Type == "pgs"}, nil
		}
	}
	return subtitleSource{}, fmt.Errorf("subtitle index %d is not available", subtitleIndex)
}

func isSupportedTextSubtitle(source subtitleSource) bool {
	codec := strings.ToLower(strings.TrimSpace(source.Codec))
	format := strings.ToLower(strings.TrimSpace(source.Format))
	return textSubtitleCodecs[codec] || textSubtitleCodecs[format]
}

func subtitleSourceCodec(source subtitleSource) string {
	codec := strings.TrimSpace(source.Codec)
	if textSubtitleCodecs[strings.ToLower(codec)] || isPGSSubtitle(codec, "") {
		return source.Codec
	}
	if strings.TrimSpace(source.Format) != "" {
		return source.Format
	}
	if codec != "" {
		return source.Codec
	}
	return source.Format
}

// findMediaByID returns the first media whose Media.ID or any Part.ID matches
// the given id. Plex media ids and part ids live in the same namespace, so a
// caller may supply either. Returns nil when there is no match.
func findMediaByID(media []components.Media, id int64) *components.Media {
	for i := range media {
		if media[i].ID == id {
			return &media[i]
		}
		for j := range media[i].Part {
			if media[i].Part[j].ID == id {
				return &media[i]
			}
		}
	}
	return nil
}

// findDefaultMedia returns the first media part suitable for transcoding,
// skipping 10-bit (main 10) encodes that don't work correctly on NVIDIA
// hardware (and maybe others). Returns nil when there is no suitable media.
func findDefaultMedia(media []components.Media) *components.Media {
	for i := range media {
		if media[i].VideoProfile != nil && *media[i].VideoProfile == "main 10" {
			continue
		}
		return &media[i]
	}
	return nil
}

// resolveMedia returns the media to use for a metadata item. When mediaIdSupplied
// is true, the returned media must match the supplied id (either by Media.ID or
// any Part.ID) and a descriptive error is returned when no media matches. When
// mediaId is omitted, the default media is selected automatically.
func resolveMedia(media []components.Media, mediaId int64, mediaIdSupplied bool) (*components.Media, error) {
	if mediaIdSupplied {
		m := findMediaByID(media, mediaId)
		if m == nil {
			return nil, fmt.Errorf("could not find media with id %d", mediaId)
		}
		return m, nil
	}

	m := findDefaultMedia(media)
	if m == nil {
		return nil, fmt.Errorf("could not find suitable media for rating key")
	}
	return m, nil
}

type subtitleCacheKey struct {
	ratingKey      string
	mediaId        int64
	subtitleIndex  int
	sourceRevision string
}

func subtitleCallerID(ctx context.Context) (string, error) {
	if user := UserFromContext(ctx); user != nil && strings.TrimSpace(user.Uuid) != "" {
		return "plex-user:" + normalizeOwnerIdentity(user.Uuid), nil
	}
	if AuthTokenFromContext(ctx) != nil {
		return "", errors.New("authenticated user is missing a stable id")
	}
	// Direct unauthenticated unit callers retain the old in-process namespace;
	// HTTP callers cannot reach subtitle handlers without validated auth.
	return "legacy", nil
}

func resolveRequestedSource(metadata *components.Metadata, mediaIDStr, partIDStr string) (*components.Media, *components.Part, error) {
	var mediaID, partID int64
	var err error
	if mediaIDStr != "" {
		mediaID, err = strconv.ParseInt(mediaIDStr, 10, 64)
		if err != nil || mediaID <= 0 {
			return nil, nil, errors.New("mediaId is invalid")
		}
	}
	if partIDStr != "" {
		partID, err = strconv.ParseInt(partIDStr, 10, 64)
		if err != nil || partID <= 0 {
			return nil, nil, errors.New("partId is invalid")
		}
	}
	if partID > 0 {
		return resolveLibraryMetadataSource(metadata, mediaID, partID)
	}
	if mediaID > 0 {
		return selectLibraryMetadataSource(metadata, mediaID, true)
	}
	return selectLibraryMetadataSource(metadata, 0, false)
}

func (a *Application) GetSubtitleStreams(ctx context.Context, ratingKeyStr string, mediaIdStr ...string) ([]SubtitleStream, error) {
	mediaID := ""
	if len(mediaIdStr) > 0 {
		mediaID = mediaIdStr[0]
	}
	return a.GetSubtitleStreamsForSource(ctx, ratingKeyStr, mediaID, "")
}

func (a *Application) GetSubtitleStreamsForSource(ctx context.Context, ratingKeyStr, mediaIdStr, partIdStr string) ([]SubtitleStream, error) {
	metadata, err := a.getMetadataItem(ctx, ratingKeyStr, AuthTokenFromContext(ctx) != nil)
	if err != nil {
		return nil, err
	}
	if len(metadata.Media) == 0 {
		return nil, nil
	}

	_, selectedPart, err := resolveRequestedSource(metadata, mediaIdStr, partIdStr)
	if err != nil {
		return nil, err
	}

	var result []SubtitleStream
	for _, plan := range enumerateSubtitleTrackPlans(selectedPart.Stream) {
		if plan.Stream.Type == "" {
			continue
		}
		result = append(result, plan.Stream)
	}

	return result, nil
}

func (a *Application) GetSubtitleEntries(ctx context.Context, ratingKeyStr, mediaIdStr string, subtitleIndex int) ([]SubtitleEntry, error) {
	return a.GetSubtitleEntriesForSource(ctx, ratingKeyStr, mediaIdStr, "", subtitleIndex)
}

func copyRequestIdentity(dst, src context.Context) context.Context {
	if token := AuthTokenFromContext(src); token != nil {
		dst = ContextWithAuthToken(dst, *token)
	}
	if user := UserFromContext(src); user != nil {
		dst = ContextWithUser(dst, *user)
	}
	if access := PlexAccessFromContext(src); access != nil {
		dst = ContextWithPlexAccess(dst, access)
	}
	return dst
}

func (a *Application) GetSubtitleEntriesForSource(ctx context.Context, ratingKeyStr, mediaIdStr, partIdStr string, subtitleIndex int) ([]SubtitleEntry, error) {
	operationCtx, cancelOperation := a.operationContext(ctx)
	defer cancelOperation()

	metadata, err := a.getMetadataItem(operationCtx, ratingKeyStr, AuthTokenFromContext(operationCtx) != nil)
	if err != nil {
		return nil, fmt.Errorf("could not get library metadata: %w", err)
	}

	media, part, err := resolveRequestedSource(metadata, mediaIdStr, partIdStr)
	if err != nil {
		return nil, err
	}
	if part == nil {
		return nil, nil
	}
	callerID, err := subtitleCallerID(operationCtx)
	if err != nil {
		return nil, err
	}
	if a.subtitleCache == nil {
		return nil, errors.New("subtitle cache is unavailable")
	}
	source, err := selectSubtitleSource(part.Stream, subtitleIndex)
	if err != nil {
		return nil, err
	}
	if source.PGS {
		return nil, fmt.Errorf("PGS subtitles cannot be extracted as text")
	}
	if source.External && !isSupportedTextSubtitle(source) {
		return nil, fmt.Errorf("external subtitle codec is not supported")
	}
	cacheKey := subtitleCacheKey{ratingKey: ratingKeyStr, mediaId: part.ID, subtitleIndex: subtitleIndex, sourceRevision: subtitleCueRevision(metadata, media, part, subtitleIndex)}
	cacheable := isSupportedTextSubtitle(source)
	checkCaches := func(checkCtx context.Context) ([]SubtitleEntry, bool) {
		if !cacheable {
			return nil, false
		}
		if entries, ok := a.subtitleCache.getForCaller(cacheKey, callerID); ok {
			return entries, true
		}
		if entries, ok := a.readStoredSubtitleCues(checkCtx, ratingKeyStr, metadata, media, part, subtitleIndex); ok {
			a.subtitleCache.setForCaller(cacheKey, entries, callerID)
			return entries, true
		}
		if a.subtitleSearch == nil || a.subtitleSearch.pool == nil {
			if entries, ok := a.subtitleDiskCache.getForCaller(cacheKey, callerID); ok {
				a.subtitleCache.setForCaller(cacheKey, entries, callerID)
				return entries, true
			}
		}
		return nil, false
	}
	if entries, ok := checkCaches(operationCtx); ok {
		return entries, nil
	}
	storeEntries := func(storeCtx context.Context, entries []SubtitleEntry) {
		if !cacheable {
			return
		}
		a.subtitleCache.setForCaller(cacheKey, entries, callerID)
		a.storeSubtitleCues(storeCtx, ratingKeyStr, metadata, media, part, subtitleIndex, entries)
		if a.subtitleSearch == nil || a.subtitleSearch.pool == nil {
			a.subtitleDiskCache.setForCaller(cacheKey, entries, callerID)
		}
	}

	entryKey := subtitleCacheEntryKey{key: cacheKey, callerID: callerID}
	return a.subtitleFlights.do(operationCtx, a.lifetime, entryKey, func(flightCtx context.Context) ([]SubtitleEntry, error) {
		reqCtx := copyRequestIdentity(flightCtx, operationCtx)
		if entries, ok := checkCaches(reqCtx); ok {
			return entries, nil
		}

		if source.External {
			entries, downloadErr := a.downloadSubtitle(reqCtx, source.StreamKey, subtitleSourceCodec(source))
			if downloadErr != nil {
				return nil, fmt.Errorf("could not download external subtitle: %w", downloadErr)
			}
			storeEntries(reqCtx, entries)
			return entries, nil
		}

		fileURL := ""
		var releaseCapability func()
		if AuthTokenFromContext(reqCtx) != nil {
			access, _, accessErr := a.callerPlexAccess(reqCtx, "")
			if accessErr != nil {
				return nil, errors.New("caller Plex access is unavailable")
			}
			if localPath, ok := a.resolveLocalPartFile(part); ok {
				fileURL = localPath
			} else {
				proxy, proxyErr := a.ensureMediaProxy()
				if proxyErr != nil {
					return nil, errors.New("Plex capability proxy is unavailable")
				}
				var issueErr error
				fileURL, releaseCapability, issueErr = proxy.IssueWithTTL(reqCtx, access, part.Key, renderTimeout)
				if issueErr != nil {
					return nil, issueErr
				}
				defer releaseCapability()
			}
		} else {
			if localPath, ok := a.resolveLocalPartFile(part); ok {
				fileURL = localPath
			} else {
				var urlErr error
				fileURL, urlErr = a.buildPlexSourceURL(part.Key, a.plexSourceToken(reqCtx, false))
				if urlErr != nil {
					return nil, urlErr
				}
			}
		}

		release, acquireErr := a.acquireSubtitleExtract(reqCtx)
		if acquireErr != nil {
			return nil, fmt.Errorf("could not acquire subtitle extractor: %w", acquireErr)
		}
		tmpFile, extractErr := extractSubtitleFullContextFn(reqCtx, fileURL, source.EmbeddedIndex)
		release()
		if extractErr != nil {
			if errors.Is(extractErr, ErrNoUsableSubtitleCues) {
				empty := []SubtitleEntry{}
				storeEntries(reqCtx, empty)
				return empty, nil
			}
			return nil, fmt.Errorf("could not extract subtitle: %w", extractErr)
		}
		defer os.Remove(tmpFile)

		entries, parseErr := ParseSRT(tmpFile)
		if parseErr != nil {
			return nil, parseErr
		}

		storeEntries(reqCtx, entries)
		return entries, nil
	})
}

// resolveLocalRawPath applies any configured path mappings to rawPath and
// returns the resolved candidate. It stat-checks the candidate first, then
// falls back to the unmapped rawPath if a mapping was applied. Returns the
// accessible local path and true when a regular file is found.
func (a *Application) resolveLocalRawPath(rawPath string) (string, bool) {
	if strings.TrimSpace(rawPath) == "" {
		return "", false
	}
	rawPath = strings.TrimSpace(rawPath)
	candidate := rawPath
	if len(a.config.Plex.PathMappings) > 0 {
		prefixes := make([]string, 0, len(a.config.Plex.PathMappings))
		for from := range a.config.Plex.PathMappings {
			prefixes = append(prefixes, from)
		}
		sort.Slice(prefixes, func(i, j int) bool {
			return len(prefixes[i]) > len(prefixes[j])
		})
		for _, from := range prefixes {
			to := a.config.Plex.PathMappings[from]
			from = strings.TrimSpace(from)
			to = strings.TrimSpace(to)
			if from == "" || to == "" {
				continue
			}
			cleanFrom := strings.TrimRight(from, "/")
			if cleanFrom == "" {
				cleanFrom = "/"
			}
			if cleanFrom == "/" && strings.HasPrefix(candidate, "/") {
				rel := strings.TrimPrefix(candidate, "/")
				candidate = filepath.Join(to, rel)
				break
			}
			if candidate == cleanFrom || strings.HasPrefix(candidate, cleanFrom+"/") {
				rel := strings.TrimPrefix(candidate, cleanFrom)
				rel = strings.TrimPrefix(rel, "/")
				candidate = filepath.Join(to, rel)
				break
			}
		}
	}
	info, err := os.Stat(candidate)
	if err == nil && info.Mode().IsRegular() {
		return candidate, true
	}
	if candidate != rawPath {
		if rawInfo, rawErr := os.Stat(rawPath); rawErr == nil && rawInfo.Mode().IsRegular() {
			return rawPath, true
		}
	}
	return "", false
}

// resolveLocalPartFile attempts to resolve a local filesystem path for part,
// applying any configured path mappings. If the resolved path exists as a regular
// file on disk, it returns the path and true, allowing FFmpeg to read directly
// from disk rather than streaming over HTTP.
func (a *Application) resolveLocalPartFile(part *components.Part) (string, bool) {
	if part == nil || part.File == nil {
		return "", false
	}
	return a.resolveLocalRawPath(*part.File)
}

func (a *Application) downloadSubtitle(ctx context.Context, streamKey, codec string) ([]SubtitleEntry, error) {
	if AuthTokenFromContext(ctx) != nil {
		access, resolver, err := a.callerPlexAccess(ctx, "")
		if err != nil {
			return nil, errors.New("caller Plex access is unavailable")
		}
		return a.downloadSubtitleWithAccess(ctx, streamKey, codec, access, resolver)
	}
	return a.downloadSubtitleWithToken(ctx, streamKey, codec, a.plexSourceToken(ctx, false))
}

func (a *Application) downloadSubtitleWithAccess(ctx context.Context, streamKey, codec string, access *PlexAccess, resolver *PlexResourceResolver) ([]SubtitleEntry, error) {
	request, err := newPlexRequest(ctx, access, http.MethodGet, streamKey)
	if err != nil {
		return nil, err
	}
	resp, err := resolver.DoPlexRequest(ctx, access, request)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("subtitle download returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLibraryResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxLibraryResponseBytes {
		return nil, errors.New("subtitle response exceeds size limit")
	}
	return parseSubtitleBody(body, codec)
}

func (a *Application) downloadSubtitleWithToken(ctx context.Context, streamKey, codec, token string) ([]SubtitleEntry, error) {
	if strings.TrimSpace(streamKey) == "" {
		return nil, errors.New("subtitle stream key is required")
	}
	if strings.HasPrefix(streamKey, "//") {
		return nil, errors.New("scheme-relative subtitle stream path is not allowed")
	}
	parsed, err := url.Parse(streamKey)
	if err != nil || parsed.User != nil || parsed.IsAbs() || !strings.HasPrefix(parsed.Path, "/") {
		return nil, errors.New("subtitle stream path is invalid")
	}
	baseOrigin, err := validatePlexOrigin(a.config.Plex.Host)
	if err != nil {
		return nil, fmt.Errorf("configured Plex origin is invalid: %w", err)
	}
	streamURL := fmt.Sprintf("%s%s", baseOrigin.String(), parsed.RequestURI())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("X-Plex-Token", token)
	}

	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) == 0 {
				return nil
			}
			if !samePlexOrigin(baseOrigin, next.URL) {
				return errors.New("subtitle redirect leaves configured Plex origin")
			}
			return nil
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("subtitle download returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLibraryResponseBytes+1))
	if err != nil || len(body) > maxLibraryResponseBytes {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("subtitle response exceeds size limit")
	}

	return parseSubtitleBody(body, codec)
}

func parseSubtitleBody(body []byte, codec string) ([]SubtitleEntry, error) {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "webvtt":
		return ParseWebVTT(body)
	case "ass", "ssa":
		return ParseASS(body)
	case "srt", "subrip", "text":
		tmpFile, err := os.CreateTemp("", "cutscene_sub_*.srt")
		if err != nil {
			return nil, err
		}
		tmpFilePath := tmpFile.Name()
		defer os.Remove(tmpFilePath)
		if _, err := tmpFile.Write(body); err != nil {
			_ = tmpFile.Close()
			return nil, err
		}
		if err := tmpFile.Close(); err != nil {
			return nil, err
		}
		return ParseSRT(tmpFilePath)
	default:
		return nil, fmt.Errorf("unsupported native subtitle codec %q", codec)
	}
}

func (a *Application) prepareExternalSubtitle(ctx context.Context, source subtitleSource, fromMs, toMs int64, subtitleOffsets ...int64) (string, error) {
	return a.prepareExternalSubtitleWithToken(ctx, source, fromMs, toMs, subtitleOffsets, a.plexSourceToken(ctx, AuthTokenFromContext(ctx) != nil))
}

func (a *Application) downloadExternalSubtitleEntriesWithToken(ctx context.Context, source subtitleSource, token string) ([]SubtitleEntry, error) {
	if !source.External || source.StreamKey == "" {
		return nil, fmt.Errorf("external subtitle stream key is missing")
	}
	if source.PGS || !isSupportedTextSubtitle(source) {
		return nil, fmt.Errorf("external subtitle codec is not supported")
	}
	var entries []SubtitleEntry
	var err error
	if UserFromContext(ctx) != nil && AuthTokenFromContext(ctx) != nil {
		access, resolver, accessErr := a.callerPlexAccess(ctx, "")
		if accessErr != nil {
			return nil, errors.New("caller Plex access is unavailable")
		}
		entries, err = a.downloadSubtitleWithAccess(ctx, source.StreamKey, subtitleSourceCodec(source), access, resolver)
	} else {
		entries, err = a.downloadSubtitleWithToken(ctx, source.StreamKey, subtitleSourceCodec(source), token)
	}
	if err != nil {
		return nil, fmt.Errorf("could not download external subtitle: %w", err)
	}
	return entries, nil
}

func (a *Application) prepareExternalSubtitleWithToken(ctx context.Context, source subtitleSource, fromMs, toMs int64, subtitleOffsets []int64, token string) (string, error) {
	entries, err := a.downloadExternalSubtitleEntriesWithToken(ctx, source, token)
	if err != nil {
		return "", err
	}
	subtitleFile, err := WriteClipSRT(entries, fromMs, toMs, subtitleOffsets...)
	if err != nil {
		return "", fmt.Errorf("could not write external subtitle: %w", err)
	}
	return subtitleFile, nil
}

func (a *Application) GetCachedSubtitleEntries(ctx context.Context, ratingKeyStr, mediaIdStr, partIdStr string, subtitleIndex int) ([]SubtitleEntry, bool) {
	if a.subtitleCache == nil {
		return nil, false
	}
	metadata, err := a.getMetadataItem(ctx, ratingKeyStr, AuthTokenFromContext(ctx) != nil)
	if err != nil {
		return nil, false
	}
	media, part, err := resolveRequestedSource(metadata, mediaIdStr, partIdStr)
	if err != nil || part == nil {
		return nil, false
	}
	return a.getCachedSubtitleEntriesForResolvedSource(ctx, ratingKeyStr, metadata, media, part, subtitleIndex)
}

// The metadata and source must already have been authorized for this caller.
func (a *Application) getCachedSubtitleEntriesForResolvedSource(ctx context.Context, ratingKeyStr string, metadata *components.Metadata, media *components.Media, part *components.Part, subtitleIndex int) ([]SubtitleEntry, bool) {
	if a.subtitleCache == nil || metadata == nil || media == nil || part == nil {
		return nil, false
	}
	callerID, err := subtitleCallerID(ctx)
	if err != nil {
		return nil, false
	}
	source, err := selectSubtitleSource(part.Stream, subtitleIndex)
	if err != nil || source.PGS || !isSupportedTextSubtitle(source) {
		return nil, false
	}
	return a.subtitleCache.getForCaller(subtitleCacheKey{
		ratingKey: ratingKeyStr, mediaId: part.ID, subtitleIndex: subtitleIndex,
		sourceRevision: subtitleCueRevision(metadata, media, part, subtitleIndex),
	}, callerID)
}

// readDurableSubtitleCuesForResolvedSource checks PostgreSQL durable cues when
// semantic search is enabled, or falls back to the local disk cue cache
// otherwise, promoting any hit into the in-memory cache.
func (a *Application) readDurableSubtitleCuesForResolvedSource(ctx context.Context, ratingKeyStr string, metadata *components.Metadata, media *components.Media, part *components.Part, subtitleIndex int) ([]SubtitleEntry, bool) {
	if metadata == nil || media == nil || part == nil {
		return nil, false
	}
	callerID, err := subtitleCallerID(ctx)
	if err != nil {
		return nil, false
	}
	cacheKey := subtitleCacheKey{
		ratingKey:      ratingKeyStr,
		mediaId:        part.ID,
		subtitleIndex:  subtitleIndex,
		sourceRevision: subtitleCueRevision(metadata, media, part, subtitleIndex),
	}
	if entries, ok := a.readStoredSubtitleCues(ctx, ratingKeyStr, metadata, media, part, subtitleIndex); ok {
		if a.subtitleCache != nil {
			a.subtitleCache.setForCaller(cacheKey, entries, callerID)
		}
		return entries, true
	}
	if a.subtitleSearch == nil || a.subtitleSearch.pool == nil {
		if entries, ok := a.subtitleDiskCache.getForCaller(cacheKey, callerID); ok {
			if a.subtitleCache != nil {
				a.subtitleCache.setForCaller(cacheKey, entries, callerID)
			}
			return entries, true
		}
	}
	return nil, false
}

func (a *Application) cacheResolvedSubtitleEntries(ctx context.Context, ratingKeyStr string, metadata *components.Metadata, media *components.Media, part *components.Part, subtitleIndex int, entries []SubtitleEntry, persistDurable bool) {
	if metadata == nil || media == nil || part == nil {
		return
	}
	callerID, err := subtitleCallerID(ctx)
	if err != nil {
		return
	}
	source, err := selectSubtitleSource(part.Stream, subtitleIndex)
	if err != nil || source.PGS || !isSupportedTextSubtitle(source) {
		return
	}
	cacheKey := subtitleCacheKey{
		ratingKey:      ratingKeyStr,
		mediaId:        part.ID,
		subtitleIndex:  subtitleIndex,
		sourceRevision: subtitleCueRevision(metadata, media, part, subtitleIndex),
	}
	if a.subtitleCache != nil {
		a.subtitleCache.setForCaller(cacheKey, entries, callerID)
	}
	if persistDurable {
		a.storeSubtitleCues(ctx, ratingKeyStr, metadata, media, part, subtitleIndex, entries)
		if a.subtitleSearch == nil || a.subtitleSearch.pool == nil {
			a.subtitleDiskCache.setForCaller(cacheKey, entries, callerID)
		}
	}
}

var errThumbValidation = errors.New("invalid thumbnail path")

const thumbnailProxyTimeout = 15 * time.Second

func (a *Application) Thumb(ctx context.Context, thumb string) (io.ReadCloser, string, error) {
	if strings.TrimSpace(thumb) == "" {
		return nil, "", fmt.Errorf("%w: path is required", errThumbValidation)
	}
	if strings.HasPrefix(thumb, "//") {
		return nil, "", fmt.Errorf("%w: scheme-relative thumbnail URL is not allowed", errThumbValidation)
	}
	parsed, err := url.Parse(thumb)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", errThumbValidation, err)
	}
	if parsed.User != nil {
		return nil, "", fmt.Errorf("%w: userinfo is not allowed", errThumbValidation)
	}

	baseOrigin, err := validatePlexOrigin(a.config.Plex.Host)
	if err != nil {
		return nil, "", fmt.Errorf("configured Plex origin is invalid: %w", err)
	}

	var targetPath string
	if parsed.IsAbs() {
		if !samePlexOrigin(baseOrigin, parsed) {
			return nil, "", fmt.Errorf("%w: thumbnail is not hosted by configured Plex", errThumbValidation)
		}
		targetPath = parsed.RequestURI()
	} else {
		if !strings.HasPrefix(parsed.Path, "/") {
			return nil, "", fmt.Errorf("%w: path must begin with /", errThumbValidation)
		}
		targetPath = parsed.RequestURI()
	}
	if !strings.HasPrefix(targetPath, "/") || strings.HasPrefix(targetPath, "//") {
		return nil, "", fmt.Errorf("%w: invalid path structure", errThumbValidation)
	}

	transcodePath := fmt.Sprintf("/photo/:/transcode?width=320&height=320&url=%s", url.QueryEscape(targetPath))

	var resp *http.Response
	if AuthTokenFromContext(ctx) != nil {
		access, resolver, accessErr := a.callerPlexAccess(ctx, "")
		if accessErr != nil {
			return nil, "", errors.New("caller Plex access is unavailable")
		}
		thumbCtx, cancelThumb := context.WithTimeout(ctx, thumbnailProxyTimeout)
		req, reqErr := newPlexRequest(thumbCtx, access, http.MethodGet, transcodePath)
		if reqErr != nil {
			cancelThumb()
			return nil, "", reqErr
		}
		req.Header.Set("Accept", "image/*")
		resp, err = resolver.DoPlexRequest(thumbCtx, access, req)
		if err != nil {
			cancelThumb()
			return nil, "", err
		}
		resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancelThumb}
	} else {
		token := a.plexSourceToken(ctx, false)
		transcodeURL := baseOrigin.String() + transcodePath

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, transcodeURL, nil)
		if reqErr != nil {
			return nil, "", reqErr
		}
		if token != "" {
			req.Header.Set("X-Plex-Token", token)
		}
		req.Header.Set("Accept", "image/*")

		client := &http.Client{
			Timeout: thumbnailProxyTimeout,
			CheckRedirect: func(next *http.Request, via []*http.Request) error {
				if len(via) == 0 {
					return nil
				}
				if !samePlexOrigin(baseOrigin, next.URL) {
					return errors.New("thumbnail redirect leaves configured Plex origin")
				}
				return nil
			},
		}

		resp, err = client.Do(req)
		if err != nil {
			return nil, "", err
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, "", fmt.Errorf("thumbnail proxy returned status %d: %s", resp.StatusCode, string(body))
	}

	contentType, _, parseErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if parseErr != nil {
		resp.Body.Close()
		return nil, "", errors.New("thumbnail proxy returned invalid content type")
	}
	switch strings.ToLower(contentType) {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		resp.Body.Close()
		return nil, "", fmt.Errorf("thumbnail proxy returned unsupported content type %q", contentType)
	}
	return resp.Body, strings.ToLower(contentType), nil
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}
