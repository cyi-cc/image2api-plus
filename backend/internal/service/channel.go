package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"backend/internal/model"
	"backend/internal/repo"
	"backend/internal/upstream"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// ChannelService manages upstream vivid-protocol channels: CRUD, upstream key
// encryption at rest, model fetching/import/binding, and live balance probes.
// The actual request dispatch lives on V1Service (it owns concurrency + events).
type ChannelService struct {
	channels *repo.ChannelRepository
	models   *repo.ModelRepository
	events   *repo.EventRepository
	conc     *ConcurrencyService
	up       *upstream.Client
	secret   []byte
}

func NewChannelService(channels *repo.ChannelRepository, models *repo.ModelRepository, events *repo.EventRepository, conc *ConcurrencyService, up *upstream.Client, secret string) *ChannelService {
	sum := sha256.Sum256([]byte("image2api-channel-keys|" + secret))
	return &ChannelService{channels: channels, models: models, events: events, conc: conc, up: up, secret: sum[:]}
}

// ChannelView is the admin list row: local stats + bound model names. Upstream
// balances are loaded separately by ListBalances so a slow upstream cannot
// delay the list (vivid parity).
type ChannelView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	BaseURL     string   `json:"base_url"`
	Enabled     bool     `json:"enabled"`
	Concurrency int      `json:"concurrency"`
	Weight      int      `json:"weight"`
	Models      []string `json:"models"`
	// RunningCount 运行中 = Redis 并发槽位实时计数（与调度器同源）；
	// FailCount 失败数 = event_logs 实时聚合（channel 数少，无需预计算）。
	RunningCount int64   `json:"running_count"`
	FailCount    int64   `json:"fail_count"`
	SuccessTotal int64   `json:"success_total"`
	UsedCredits  float64 `json:"used_credits"`
	LastUsedAt   *int64  `json:"last_used_at"`
	CreatedAt    int64   `json:"created_at"`
	UpdatedAt    int64   `json:"updated_at"`
}

// ChannelBalance is one upstream /v1/balance probe result. A nil balance means
// the upstream does not implement the endpoint or the probe failed.
type ChannelBalance struct {
	ID              string `json:"id"`
	UpstreamBalance *int64 `json:"upstream_balance"`
}

func (s *ChannelService) List(ctx context.Context) ([]ChannelView, error) {
	items, err := s.channels.List(ctx)
	if err != nil {
		return nil, err
	}
	fails, _ := s.events.FailedByAccount(ctx)
	out := make([]ChannelView, len(items))
	for i, ch := range items {
		out[i] = ChannelView{
			ID:           ch.ID,
			Name:         ch.Name,
			BaseURL:      ch.BaseURL,
			Enabled:      ch.Enabled,
			Concurrency:  ch.Concurrency,
			Weight:       ch.Weight,
			RunningCount: int64(s.conc.Count(ctx, "conc:c:"+ch.ID)),
			FailCount:    fails[ch.ID],
			SuccessTotal: ch.SuccessTotal,
			UsedCredits:  ch.UsedCredits,
			CreatedAt:    ch.CreatedAt.Unix(),
			UpdatedAt:    ch.UpdatedAt.Unix(),
		}
		if ch.LastUsedAt != nil {
			t := ch.LastUsedAt.Unix()
			out[i].LastUsedAt = &t
		}
		if ids, err := s.channels.ModelIDsByChannel(ctx, ch.ID); err == nil {
			names := make([]string, 0, len(ids))
			for _, id := range ids {
				if m, err := s.models.Get(ctx, id); err == nil {
					names = append(names, m.EffectiveName())
				} else {
					names = append(names, id)
				}
			}
			out[i].Models = names
		}
	}
	return out, nil
}

const (
	channelBalanceParallelism  = 4
	channelBalanceProbeTimeout = 5 * time.Second
	channelBalancesTimeout     = 10 * time.Second
)

// ListBalances probes every channel's upstream balance with global parallelism
// capped at 4 and a total 10s budget. Failures stay null so the UI shows "-".
func (s *ChannelService) ListBalances(ctx context.Context) ([]ChannelBalance, error) {
	items, err := s.channels.List(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, channelBalancesTimeout)
	defer cancel()
	out := make([]ChannelBalance, len(items))
	sem := make(chan struct{}, channelBalanceParallelism)
	var wg sync.WaitGroup
	for i, ch := range items {
		out[i].ID = ch.ID
		key := s.decrypt(ch.APIKeyEnc)
		if key == "" {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return out, nil
		}
		wg.Add(1)
		go func(i int, ch model.Channel, key string) {
			defer wg.Done()
			defer func() { <-sem }()
			pctx, pcancel := context.WithTimeout(ctx, channelBalanceProbeTimeout)
			defer pcancel()
			if bal, berr := s.up.Balance(pctx, ch.BaseURL, key); berr == nil && bal != nil {
				out[i].UpstreamBalance = bal
			}
		}(i, ch, key)
	}
	wg.Wait()
	return out, nil
}

// SaveChannelDto is the admin create/update payload. ApiKey empty or the mask
// placeholder keeps the existing key on update; required on create.
type SaveChannelDto struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	APIKey      string `json:"api_key"`
	Enabled     bool   `json:"enabled"`
	Concurrency int    `json:"concurrency"`
	Weight      int    `json:"weight"`
}

// Save upserts a channel. When the connection itself changes (new channel,
// new key or new base URL) the upstream catalog must load successfully first —
// a broken connection is never persisted. The catalog is applied in the same
// transaction as the channel row (vivid parity: atomic save + model sync).
// Edits that touch only name / enabled / concurrency / weight skip the upstream
// call and leave bindings untouched. The returned warning carries non-fatal
// catalog notes ("upstream removed models", skipped invalid specs).
func (s *ChannelService) Save(ctx context.Context, d SaveChannelDto) (*model.Channel, string, error) {
	name := strings.TrimSpace(d.Name)
	base := strings.TrimRight(strings.TrimSpace(d.BaseURL), "/")
	if base == "" {
		return nil, "", errors.New("base_url required")
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, "", errors.New("base_url must start with http:// or https://")
	}
	if d.Concurrency < 0 || d.Concurrency > math.MaxInt32 {
		return nil, "", errors.New("并发数需在 0-2147483647 之间（0 = 不限制）")
	}
	if d.Weight < 0 || d.Weight > 100 {
		return nil, "", errors.New("配比需在 1-100 之间")
	}
	weight := d.Weight
	if weight < 1 {
		weight = 1
	}
	apiKey := strings.TrimSpace(d.APIKey)
	newKey := apiKey != "" && !strings.Contains(apiKey, "•") && !strings.Contains(apiKey, "*")
	creating := strings.TrimSpace(d.ID) == ""
	id := strings.TrimSpace(d.ID)
	var before *model.Channel
	var err error
	if creating {
		if !newKey {
			return nil, "", errors.New("api_key required")
		}
		id = "ch-" + randomUpper(10)
	} else {
		before, err = s.channels.Get(ctx, id)
		if err != nil {
			return nil, "", err
		}
	}
	if name == "" {
		name = base
	}

	// Fetch the candidate connection outside the transaction so a slow upstream
	// never holds the row lock.
	var catalog *channelModelCatalog
	if creating || newKey || base != beforeBase(before) {
		key := apiKey
		if !newKey && before != nil {
			key = s.decrypt(before.APIKeyEnc)
		}
		catalog, err = s.fetchChannelCatalog(ctx, base, key)
		if err != nil {
			return nil, "", errors.New("上游请求失败")
		}
		if !creating && len(catalog.skipped) > 0 {
			// An old connection's tolerances do not prove the new one is usable.
			return nil, "", errors.New("上游请求失败")
		}
	}

	ciphertext := ""
	if newKey {
		ciphertext, err = s.encrypt(apiKey)
		if err != nil {
			return nil, "", err
		}
	}

	var row *model.Channel
	var warn string
	err = s.channels.Transaction(ctx, func(tx *gorm.DB) error {
		chRepo := repo.NewChannelRepository(tx)
		modelRepo := repo.NewModelRepository(tx)
		var terr error
		if creating {
			row = &model.Channel{
				ID:          id,
				Name:        name,
				BaseURL:     base,
				APIKeyEnc:   ciphertext,
				Enabled:     d.Enabled,
				Concurrency: d.Concurrency,
				Weight:      weight,
			}
			terr = chRepo.Create(ctx, row)
		} else {
			current, gerr := chRepo.GetForUpdate(ctx, id)
			if gerr != nil {
				return gerr
			}
			if err := channelConnectionChanged(before, current); err != nil {
				return err
			}
			patch := map[string]any{
				"name":        name,
				"base_url":    base,
				"enabled":     d.Enabled,
				"concurrency": d.Concurrency,
				"weight":      weight,
			}
			if newKey {
				patch["api_key_enc"] = ciphertext
			}
			row, terr = chRepo.Update(ctx, id, patch)
		}
		if terr != nil {
			return terr
		}
		if catalog != nil {
			warn, terr = s.applyChannelCatalog(ctx, chRepo, modelRepo, row.ID, catalog)
		}
		return terr
	})
	if err != nil {
		return nil, "", err
	}
	return row, warn, nil
}

func beforeBase(ch *model.Channel) string {
	if ch == nil {
		return ""
	}
	return ch.BaseURL
}

// channelConnectionChanged compares the connection snapshot loaded before the
// upstream fetch with the row under lock — a concurrent key/base edit must not
// commit a catalog fetched from the old connection.
func channelConnectionChanged(before, current *model.Channel) error {
	if before == nil || current == nil ||
		before.BaseURL != current.BaseURL || before.APIKeyEnc != current.APIKeyEnc {
		return errors.New("渠道连接已变更，请重试")
	}
	return nil
}

// SyncModels manually triggers a full upstream-model sync for a saved channel
// (same truth semantics as the save path). An unreachable upstream or empty
// model list is a hard error.
func (s *ChannelService) SyncModels(ctx context.Context, channelID string) (string, error) {
	if _, err := s.channels.Get(ctx, strings.TrimSpace(channelID)); err != nil {
		return "", err
	}
	warn, err := s.syncChannelModels(ctx, channelID)
	if err != nil {
		return "", err
	}
	if warn != "" {
		return warn, nil
	}
	return "已同步上游模型", nil
}

// syncChannelModels full-syncs a saved channel: upstream /v1/models is the
// truth, bindings on this channel that disappeared are unlinked, but local
// models/specs/prices are never deleted (vivid parity).
func (s *ChannelService) syncChannelModels(ctx context.Context, channelID string) (string, error) {
	ch, err := s.channels.Get(ctx, channelID)
	if err != nil {
		return "", err
	}
	key := s.decrypt(ch.APIKeyEnc)
	if key == "" {
		return "", errors.New("无法解密上游密钥")
	}
	catalog, err := s.fetchChannelCatalog(ctx, ch.BaseURL, key)
	if err != nil {
		return "", err
	}
	var warn string
	err = s.channels.Transaction(ctx, func(tx *gorm.DB) error {
		chRepo := repo.NewChannelRepository(tx)
		current, gerr := chRepo.GetForUpdate(ctx, channelID)
		if gerr != nil {
			return gerr
		}
		if err := channelConnectionChanged(ch, current); err != nil {
			return err
		}
		warn, gerr = s.applyChannelCatalog(ctx, chRepo, repo.NewModelRepository(tx), channelID, catalog)
		return gerr
	})
	return warn, err
}

// channelModelCatalog is one upstream /v1/models snapshot. listed includes
// every upstream id (even rows whose spec is invalid); specs/previews contain
// only usable rows; skipped carries human-readable invalid entries.
type channelModelCatalog struct {
	listed  map[string]bool
	models  []upstream.RemoteModel
	specs   []ChannelModelSpec
	skipped []string
}

func (s *ChannelService) fetchChannelCatalog(ctx context.Context, base, key string) (*channelModelCatalog, error) {
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	models, err := s.up.Models(fctx, base, key)
	if err != nil {
		return nil, err
	}
	return normalizeChannelCatalog(models)
}

func normalizeChannelCatalog(models []upstream.RemoteModel) (*channelModelCatalog, error) {
	if len(models) == 0 {
		return nil, errors.New("上游未返回任何模型")
	}
	catalog := &channelModelCatalog{listed: make(map[string]bool, len(models))}
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		if id == "" || len(id) > 64 || strings.ContainsRune(id, '\x00') || catalog.listed[id] {
			return nil, errors.New("上游模型标识无效或重复")
		}
		catalog.listed[id] = true
		m.ID = id
		spec, serr := normalizeRemoteModel(m)
		if serr != nil {
			catalog.skipped = append(catalog.skipped, id+"："+serr.Error())
			continue
		}
		catalog.models = append(catalog.models, m)
		catalog.specs = append(catalog.specs, spec)
	}
	if len(catalog.specs) == 0 {
		return nil, fmt.Errorf("上游模型均规格异常，已跳过同步：%s", strings.Join(catalog.skipped, "；"))
	}
	return catalog, nil
}

// applyChannelCatalog upserts every upstream model and rebinds them to the
// channel. Existing local aliases win over the upstream id: a binding whose
// local model differs from the upstream id keeps that local name (vivid's
// applyCatalog semantics). Must run inside the channel's row-lock transaction.
func (s *ChannelService) applyChannelCatalog(ctx context.Context, chRepo *repo.ChannelRepository, modelRepo *repo.ModelRepository, channelID string, catalog *channelModelCatalog) (string, error) {
	bindings, err := chRepo.Bindings(ctx, channelID)
	if err != nil {
		return "", fmt.Errorf("channel: load bindings for sync: %w", err)
	}
	aliases := make(map[string][]string, len(bindings))
	byCode := make(map[string]string, len(bindings))
	stale := make([]string, 0)
	for _, b := range bindings {
		upstreamID := b.UpstreamModel
		if upstreamID == "" {
			upstreamID = b.ModelID // legacy rows
		}
		aliases[upstreamID] = append(aliases[upstreamID], b.ModelID)
		byCode[b.ModelID] = upstreamID
		if !catalog.listed[upstreamID] {
			stale = append(stale, b.ModelID)
		}
	}
	specs := make([]ChannelModelSpec, 0, len(catalog.specs))
	skipped := slices.Clone(catalog.skipped)
	for _, spec := range catalog.specs {
		if codes := aliases[spec.ID]; len(codes) > 0 {
			for _, code := range codes {
				bound := spec
				if code != spec.ID {
					bound.Alias = code
				}
				specs = append(specs, bound)
			}
			continue
		}
		if occupied, ok := byCode[spec.ID]; ok && occupied != spec.ID {
			skipped = append(skipped, spec.ID+"：本地模型名已被其他上游模型使用")
			continue
		}
		specs = append(specs, spec)
	}
	if _, _, err := linkModelSpecs(ctx, chRepo, modelRepo, channelID, specs); err != nil {
		return "", err
	}
	upstreamIDs := make([]string, 0, len(catalog.listed))
	for id := range catalog.listed {
		upstreamIDs = append(upstreamIDs, id)
	}
	if err := chRepo.UnbindExcept(ctx, channelID, upstreamIDs); err != nil {
		return "", fmt.Errorf("channel: unlink unavailable models: %w", err)
	}
	slices.Sort(stale)
	slices.Sort(skipped)
	notes := make([]string, 0, 2)
	if len(stale) > 0 {
		notes = append(notes, fmt.Sprintf("上游已移除模型：%s", strings.Join(stale, "、")))
	}
	if len(skipped) > 0 {
		notes = append(notes, fmt.Sprintf("跳过 %d 个异常项：%s", len(skipped), strings.Join(skipped, "；")))
	}
	return strings.Join(notes, "；"), nil
}

// normalizeRemoteModel validates an upstream /v1/models item into an import
// spec (alias = upstream id).
func normalizeRemoteModel(m upstream.RemoteModel) (ChannelModelSpec, error) {
	spec := ChannelModelSpec{
		ID:              m.ID,
		Kind:            m.Kind,
		Qualities:       m.Qualities,
		Duration:        m.Duration,
		RefImages:       m.RefImages,
		RefVideos:       m.RefVideos,
		RefAudios:       m.RefAudios,
		RefVideoSeconds: m.RefVideoSeconds,
		RefAudioSeconds: m.RefAudioSeconds,
	}
	if err := validateSpecBasics(&spec); err != nil {
		return spec, err
	}
	if err := validateSpecDuration(spec.Kind, spec.Duration); err != nil {
		return spec, err
	}
	return spec, nil
}

// validateSpecBasics normalizes + validates the non-duration spec fields —
// the same checks vivid's normalizeUpstreamModel applies on import.
func validateSpecBasics(spec *ChannelModelSpec) error {
	spec.ID = strings.TrimSpace(spec.ID)
	if spec.ID == "" || len(spec.ID) > 64 {
		return errors.New("上游模型标识需为 1-64 字符")
	}
	spec.Kind = strings.ToLower(strings.TrimSpace(spec.Kind))
	switch spec.Kind {
	case "image", "video", "text":
	default:
		return fmt.Errorf("仅支持 image / video / text 模型（收到 %q）", spec.Kind)
	}
	qualities, err := normalizeQualities(spec.Qualities)
	if err != nil {
		return err
	}
	if len(qualities) == 0 {
		if spec.Kind != "text" {
			return errors.New("模型没有清晰度档位")
		}
		// V1 text models do not expose internal pricing tiers; the local side
		// still needs one per-call placeholder tier (vivid parity).
		qualities = []string{"按次"}
		spec.defaultTextTier = true
	}
	spec.Qualities = qualities
	for _, v := range []struct {
		name string
		n    int64
	}{{"参考图", spec.RefImages}, {"参考视频", spec.RefVideos}, {"参考音频", spec.RefAudios}} {
		if v.n < 0 || v.n > 99 {
			return fmt.Errorf("%s上限需在 0-99 之间", v.name)
		}
	}
	if spec.RefVideoSeconds < 0 {
		spec.RefVideoSeconds = 0
	}
	if spec.RefAudioSeconds < 0 {
		spec.RefAudioSeconds = 0
	}
	return nil
}

// normalizeQualities trims, rejects blanks/over-16-char labels, dedupes and
// caps the tier list at 12 — order is the upstream's.
func normalizeQualities(in []string) ([]string, error) {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, q := range in {
		q = strings.TrimSpace(q)
		if q == "" || len(q) > 16 {
			return nil, errors.New("清晰度档位需为 1-16 字符且不能为空")
		}
		if !seen[q] {
			seen[q] = true
			out = append(out, q)
		}
	}
	if len(out) > 12 {
		return nil, errors.New("清晰度档位最多 12 个")
	}
	return out, nil
}

// validateSpecDuration enforces the vivid duration rules: only video models
// read the duration field (image/text ignore it), and video must declare one —
// options = 1-12 discrete seconds (each 1-3600), range = 1 ≤ min ≤ max ≤ 3600.
func validateSpecDuration(kind string, d *upstream.RemoteDuration) error {
	if kind != "video" {
		return nil
	}
	if d == nil {
		return errors.New("视频模型缺少时长能力描述")
	}
	switch d.Mode {
	case "options":
		if len(d.Options) == 0 || len(d.Options) > 12 {
			return errors.New("可选时长需为 1-12 个")
		}
		for _, v := range d.Options {
			if v < 1 || v > 3600 {
				return errors.New("可选时长需在 1-3600 秒之间")
			}
		}
		// vivid normalizeDuration 同款：离散档去重并按秒数升序落库。
		slices.Sort(d.Options)
		d.Options = slices.Compact(d.Options)
	case "range":
		minV, maxV := derefInt64(d.Min), derefInt64(d.Max)
		if minV < 1 || maxV > 3600 || minV > maxV {
			return errors.New("时长范围需满足 1 ≤ 最小 ≤ 最大 ≤ 3600")
		}
	default:
		return errors.New("时长模式仅支持 options / range")
	}
	return nil
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// ErrChannelBusy rejects deleting a channel that still has in-flight jobs.
var ErrChannelBusy = errors.New("渠道仍有运行中的任务，暂不能删除")

// Delete removes a channel and its bindings only. Models that lose their last
// channel simply stop being sellable; their specs and pricing stay so a later
// re-import revives them (vivid parity). A channel with running jobs is kept.
func (s *ChannelService) Delete(ctx context.Context, id string) error {
	if s.conc.Count(ctx, "conc:c:"+id) > 0 {
		return ErrChannelBusy
	}
	return s.channels.Transaction(ctx, func(tx *gorm.DB) error {
		chRepo := repo.NewChannelRepository(tx)
		if _, err := chRepo.GetForUpdate(ctx, id); err != nil {
			return err
		}
		if err := chRepo.DeleteBindingsByChannel(ctx, id); err != nil {
			return err
		}
		n, err := chRepo.Delete(ctx, id)
		if err != nil {
			return err
		}
		if n == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}

// FetchModelsDto resolves credentials for a model fetch: Id uses the stored
// channel's key; otherwise BaseURL+ApiKey preview an unsaved channel.
type FetchModelsDto struct {
	ID      string `json:"id"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

// FetchModels lists the upstream's sellable models; when a saved channel id is
// given, items already bound to that channel are flagged Bound (with the local
// alias echoed back) and bindings the upstream dropped are returned as Missing
// rows for the cleanup section.
func (s *ChannelService) FetchModels(ctx context.Context, d FetchModelsDto) ([]upstream.RemoteModel, error) {
	base, key, err := s.resolveCreds(ctx, d.ID, d.BaseURL, d.APIKey)
	if err != nil {
		return nil, err
	}
	catalog, err := s.fetchChannelCatalog(ctx, base, key)
	if err != nil {
		return nil, err
	}
	items := append([]upstream.RemoteModel(nil), catalog.models...)
	if strings.TrimSpace(d.ID) == "" {
		return items, nil
	}
	bindings, err := s.channels.Bindings(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	for _, b := range bindings {
		upstreamID := b.UpstreamModel
		if upstreamID == "" {
			upstreamID = b.ModelID // legacy rows
		}
		if catalog.listed[upstreamID] {
			for i := range items {
				if items[i].ID != upstreamID {
					continue
				}
				items[i].Bound = true
				if b.ModelID != upstreamID && items[i].Alias == "" {
					items[i].Alias = b.ModelID
				}
				break
			}
			continue
		}
		// Bound locally but no longer offered upstream: keep it visible so the
		// admin can confirm unlinking instead of silently losing the binding.
		m, gerr := s.models.GetAny(ctx, b.ModelID)
		if gerr != nil || m == nil {
			continue
		}
		items = append(items, missingRemoteModel(m, upstreamID))
	}
	return items, nil
}

// missingRemoteModel 已绑定但上游已移除的本地模型 → 同步弹窗待清理项。
// ID 取上游标识（解绑/清理的定位键），Alias 回填本地上架名便于展示（同 vivid
// missingModelSpec）。
func missingRemoteModel(m *model.ModelConfig, upstreamID string) upstream.RemoteModel {
	item := upstream.RemoteModel{
		ID:              upstreamID,
		Kind:            m.Type,
		Qualities:       repo.JSONStrings(m.Resolutions),
		RefImages:       int64(m.MaxReferenceImages),
		RefVideos:       int64(m.MaxReferenceVideos),
		RefAudios:       int64(m.MaxReferenceAudios),
		RefVideoSeconds: int64(m.MaxRefVideoSeconds),
		RefAudioSeconds: int64(m.MaxRefAudioSeconds),
		Bound:           true,
		Missing:         true,
	}
	if m.ID != upstreamID {
		item.Alias = m.ID
	}
	if m.Type == "video" {
		if durs := repo.JSONStrings(m.Durations); len(durs) > 0 {
			opts := make([]int64, 0, len(durs))
			for _, d := range durs {
				opts = append(opts, int64(parseDurationSeconds(d)))
			}
			item.Duration = &upstream.RemoteDuration{Mode: "options", Options: opts}
		} else if m.DurationMin > 0 || m.DurationMax > 0 {
			lo, hi := int64(m.DurationMin), int64(m.DurationMax)
			item.Duration = &upstream.RemoteDuration{Mode: "range", Min: &lo, Max: &hi}
		}
	}
	return item
}

// PurgeOrphanModels sweeps model_configs rows left over from the provider era:
// an unbound model can never be routed, so any row that didn't come through a
// channel import (provider != "channel") is deleted at startup. Channel-typed
// orphans keep their pricing config for a later rebind.
func (s *ChannelService) PurgeOrphanModels(ctx context.Context) (int, error) {
	ids, err := s.channels.OrphanModelIDs(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		m, gerr := s.models.GetAny(ctx, id)
		if gerr != nil || m == nil || m.Provider == "channel" {
			continue
		}
		// provider 时代残留行没有复活路径，直接物理删除，不留软删垃圾。
		if _, derr := s.models.DeleteHard(ctx, id); derr == nil {
			n++
		}
	}
	return n, nil
}

// ChannelModelSpec is one model the admin ticks for import (same shape as the
// upstream /v1/models item plus an optional local alias).
type ChannelModelSpec struct {
	ID              string                   `json:"id"`
	Alias           string                   `json:"alias"`
	Kind            string                   `json:"kind"`
	Qualities       []string                 `json:"qualities"`
	Duration        *upstream.RemoteDuration `json:"duration,omitempty"`
	RefImages       int64                    `json:"refImages"`
	RefVideos       int64                    `json:"refVideos"`
	RefAudios       int64                    `json:"refAudios"`
	RefVideoSeconds int64                    `json:"refVideoSeconds,omitempty"`
	RefAudioSeconds int64                    `json:"refAudioSeconds,omitempty"`
	// defaultTextTier marks a text model whose upstream omitted quality tiers;
	// the local placeholder tier must not overwrite an admin's single tier.
	defaultTextTier bool
}

func (s *ChannelService) resolveCreds(ctx context.Context, id, base, key string) (string, string, error) {
	if strings.TrimSpace(id) != "" {
		ch, err := s.channels.Get(ctx, id)
		if err != nil {
			return "", "", err
		}
		return strings.TrimRight(ch.BaseURL, "/"), s.decrypt(ch.APIKeyEnc), nil
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" || strings.TrimSpace(key) == "" {
		return "", "", errors.New("id or base_url+api_key required")
	}
	return base, strings.TrimSpace(key), nil
}

// ImportResult tallies what one import pass did: models created / spec-updated
// and bindings removed because the upstream dropped the model.
type ImportResult struct {
	Created int
	Updated int
	Removed int
}

// ImportModels creates/updates local model rows for the ticked specs and binds
// them to the channel. The preview can be stale, so the upstream catalog is
// re-read first and the imported spec always comes from that fresh snapshot
// (the client only chooses upstream ids and local aliases). Missing bindings
// are unlinked but never delete local models/specs/prices (vivid parity).
func (s *ChannelService) ImportModels(ctx context.Context, channelID string, specs []ChannelModelSpec, removeMissing []string) (ImportResult, error) {
	var res ImportResult
	ch, err := s.channels.Get(ctx, channelID)
	if err != nil {
		return res, err
	}
	if len(specs) > 50 {
		return res, errors.New("单次最多导入 50 个模型")
	}
	removeMissing, err = normalizeRemoveMissing(removeMissing)
	if err != nil {
		return res, err
	}
	selected := make([]ChannelModelSpec, 0, len(specs))
	selectedUpstream := make(map[string]bool, len(specs))
	seenAliases := make(map[string]string, len(specs)) // localID → 上游 id
	for _, spec := range specs {
		if verr := validateSpecBasics(&spec); verr != nil {
			return res, fmt.Errorf("模型 %s：%w", strings.TrimSpace(spec.ID), verr)
		}
		upID := spec.ID
		if verr := validateSpecDuration(spec.Kind, spec.Duration); verr != nil {
			return res, fmt.Errorf("模型 %s：%w", upID, verr)
		}
		alias := strings.TrimSpace(spec.Alias)
		if alias == upID {
			return res, fmt.Errorf("「%s」别名不能与上游模型同名，留空即可", upID)
		}
		if len(alias) > 64 {
			return res, fmt.Errorf("模型 %s：别名需为 1-64 字符", upID)
		}
		localID := alias
		if localID == "" {
			localID = upID
		}
		if prev, dup := seenAliases[localID]; dup && prev != upID {
			return res, fmt.Errorf("别名 %s 被多个上游模型复用", localID)
		}
		seenAliases[localID] = upID
		selectedUpstream[upID] = true
		spec.Alias = alias
		selected = append(selected, spec)
	}
	// The preview may be stale; validate the selection and use current specs.
	key := s.decrypt(ch.APIKeyEnc)
	if key == "" {
		return res, errors.New("无法解密上游密钥")
	}
	catalog, err := s.fetchChannelCatalog(ctx, ch.BaseURL, key)
	if err != nil {
		return res, err
	}
	removeMissing = slices.DeleteFunc(removeMissing, func(upstreamID string) bool {
		return selectedUpstream[upstreamID]
	})
	removeMissing = slices.DeleteFunc(removeMissing, func(upstreamID string) bool {
		return catalog.listed[upstreamID]
	})
	byUpstream := make(map[string]ChannelModelSpec, len(catalog.specs))
	for _, spec := range catalog.specs {
		byUpstream[spec.ID] = spec
	}
	for i, sel := range selected {
		current, ok := byUpstream[sel.ID]
		if !ok {
			return res, errors.New("上游模型已变更，请重新拉取")
		}
		current.Alias = sel.Alias
		selected[i] = current
	}

	err = s.channels.Transaction(ctx, func(tx *gorm.DB) error {
		chRepo := repo.NewChannelRepository(tx)
		modelRepo := repo.NewModelRepository(tx)
		current, gerr := chRepo.GetForUpdate(ctx, channelID)
		if gerr != nil {
			return gerr
		}
		if err := channelConnectionChanged(ch, current); err != nil {
			return err
		}
		created, updated, lerr := linkModelSpecs(ctx, chRepo, modelRepo, channelID, selected)
		if lerr != nil {
			return lerr
		}
		res.Created, res.Updated = created, updated
		for _, upstreamID := range removeMissing {
			n, derr := chRepo.UnbindByUpstream(ctx, channelID, upstreamID)
			if derr != nil {
				return fmt.Errorf("channel: unlink model %s failed: %w", upstreamID, derr)
			}
			res.Removed += int(n)
		}
		return nil
	})
	return res, err
}

// linkModelSpecs upserts each selected model (spec follows the upstream) and
// rebinds it to the channel. Soft-deleted rows are revived with their counters
// and pricing intact. Must run inside a transaction.
func linkModelSpecs(ctx context.Context, chRepo *repo.ChannelRepository, modelRepo *repo.ModelRepository, channelID string, specs []ChannelModelSpec) (created, updated int, err error) {
	for _, spec := range specs {
		localID := strings.TrimSpace(spec.Alias)
		if localID == "" {
			localID = spec.ID
		}
		// GetAny: 软删行也纳入——重导同一模型时复活原行，计数/定价不丢。
		existing, gerr := modelRepo.GetAny(ctx, localID)
		if gerr != nil && !errors.Is(gerr, gorm.ErrRecordNotFound) {
			return 0, 0, fmt.Errorf("model %s: %w", localID, gerr)
		}
		if existing != nil && existing.Type != "" && spec.Kind != "" && existing.Type != spec.Kind {
			return 0, 0, fmt.Errorf("模型 %s 已存在且类型不同（%s）", localID, existing.Type)
		}
		var local *model.ModelConfig
		if existing != nil && existing.ID == localID {
			local = existing
			if spec.defaultTextTier {
				// The upstream omitted the tier name, not the local pricing tier.
				if tiers := repo.JSONStrings(local.Resolutions); len(tiers) == 1 {
					spec.Qualities = tiers
				}
			}
		}
		switch {
		case local == nil:
			patch := modelPatchFromSpec(spec, nil)
			local = &model.ModelConfig{
				ID:        localID,
				Name:      localID,
				Type:      spec.Kind,
				Provider:  "channel",
				Ratios:    jsonArray([]string{"16:9"}),
				Prices:    datatypes.JSONMap{},
				CreatedAt: time.Now(),
			}
			applySpec(local, patch)
			if err := modelRepo.Create(ctx, local); err != nil {
				return 0, 0, fmt.Errorf("model %s: %w", localID, err)
			}
			created++
		case local.DeletedAt.Valid || !modelSpecUnchanged(local, spec):
			// 规格有变化（或软删行复活）才算“更新”；原样重导不打扰定价行。
			patch := modelPatchFromSpec(spec, local)
			if local.DeletedAt.Valid {
				patch["deleted_at"] = nil // revive
			}
			if _, err := modelRepo.UpdateAny(ctx, localID, patch); err != nil {
				return 0, 0, fmt.Errorf("model %s: %w", localID, err)
			}
			updated++
		}
		if err := chRepo.Bind(ctx, channelID, localID, spec.ID); err != nil {
			return 0, 0, err
		}
	}
	return created, updated, nil
}

// normalizeRemoveMissing 清理列表去空去重 + 长度校验；空数组 = 本次不清理。
func normalizeRemoveMissing(in []string) ([]string, error) {
	if len(in) > 200 {
		return nil, errors.New("单次最多清理 200 个模型")
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if len(id) > 64 {
			return nil, errors.New("上游模型标识需为 1-64 字符")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// ImportSummary renders the post-import result line (vivid parity):
// "新增 N 个模型、更新 M 个模型、移除 K 个上游已移除模型"，
// all-unchanged → "所有模型均已是最新版本".
func ImportSummary(res ImportResult) string {
	parts := make([]string, 0, 3)
	if res.Created > 0 {
		parts = append(parts, fmt.Sprintf("新增 %d 个模型", res.Created))
	}
	if res.Updated > 0 {
		parts = append(parts, fmt.Sprintf("更新 %d 个模型", res.Updated))
	}
	if res.Removed > 0 {
		parts = append(parts, fmt.Sprintf("移除 %d 个上游已移除模型", res.Removed))
	}
	if len(parts) == 0 {
		return "所有模型均已是最新版本"
	}
	return strings.Join(parts, "、")
}

// modelSpecUnchanged reports whether the stored row already matches the
// upstream spec field-for-field — only a mismatch counts as an "update".
func modelSpecUnchanged(m *model.ModelConfig, spec ChannelModelSpec) bool {
	if !strSlicesEqual(repo.JSONStrings(m.Resolutions), spec.Qualities) {
		return false
	}
	if int64(m.MaxReferenceImages) != spec.RefImages ||
		int64(m.MaxReferenceVideos) != spec.RefVideos ||
		int64(m.MaxReferenceAudios) != spec.RefAudios ||
		int64(m.MaxRefVideoSeconds) != spec.RefVideoSeconds ||
		int64(m.MaxRefAudioSeconds) != spec.RefAudioSeconds {
		return false
	}
	// The derived fields the patch writes when refs are accepted.
	if spec.RefImages+spec.RefVideos+spec.RefAudios > 0 {
		if m.ReferenceMode != "asset" || m.ImageToImage != (spec.RefImages > 0) {
			return false
		}
	}
	if spec.Kind == "video" && spec.Duration != nil {
		switch spec.Duration.Mode {
		case "options":
			want := make([]string, 0, len(spec.Duration.Options))
			for _, s := range spec.Duration.Options {
				want = append(want, fmt.Sprintf("%ds", s))
			}
			if !strSlicesEqual(repo.JSONStrings(m.Durations), want) ||
				m.DurationMin != 0 || m.DurationMax != 0 {
				return false
			}
		case "range":
			if len(repo.JSONStrings(m.Durations)) != 0 ||
				m.DurationMin != int(derefInt64(spec.Duration.Min)) ||
				m.DurationMax != int(derefInt64(spec.Duration.Max)) {
				return false
			}
		}
	}
	return true
}

func strSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// modelPatchFromSpec maps an upstream model spec onto model_configs columns.
// Prices/alias are intentionally untouched on update so admin pricing survives
// re-import.
func modelPatchFromSpec(spec ChannelModelSpec, existing *model.ModelConfig) map[string]any {
	patch := map[string]any{
		"type":                  spec.Kind,
		"resolutions":           jsonArray(spec.Qualities),
		"max_reference_images":  spec.RefImages,
		"max_reference_videos":  spec.RefVideos,
		"max_reference_audios":  spec.RefAudios,
		"max_ref_video_seconds": spec.RefVideoSeconds,
		"max_ref_audio_seconds": spec.RefAudioSeconds,
	}
	if spec.RefImages+spec.RefVideos+spec.RefAudios > 0 {
		patch["reference_mode"] = "asset"
		patch["image_to_image"] = spec.RefImages > 0
	}
	// 时长只对 video 生效（image/text 无视上游 duration 字段，同 vivid）。
	if d := spec.Duration; d != nil && spec.Kind == "video" {
		switch d.Mode {
		case "options":
			opts := make([]string, 0, len(d.Options))
			for _, s := range d.Options {
				opts = append(opts, fmt.Sprintf("%ds", s))
			}
			patch["durations"] = jsonArray(opts)
			patch["duration_min"], patch["duration_max"] = int64(0), int64(0)
		case "range":
			patch["durations"] = jsonArray([]string{})
			patch["duration_min"], patch["duration_max"] = derefInt64(d.Min), derefInt64(d.Max)
		}
	}
	return patch
}

func applySpec(m *model.ModelConfig, patch map[string]any) {
	if v, ok := patch["resolutions"]; ok {
		m.Resolutions = datatypes.JSON(mustJSON(v))
	}
	if v, ok := patch["durations"]; ok {
		m.Durations = datatypes.JSON(mustJSON(v))
	}
	if v, ok := patch["duration_min"]; ok {
		m.DurationMin = int(v.(int64))
	}
	if v, ok := patch["duration_max"]; ok {
		m.DurationMax = int(v.(int64))
	}
	m.MaxReferenceImages = int(specInt(patch, "max_reference_images"))
	m.MaxReferenceVideos = int(specInt(patch, "max_reference_videos"))
	m.MaxReferenceAudios = int(specInt(patch, "max_reference_audios"))
	m.MaxRefVideoSeconds = int(specInt(patch, "max_ref_video_seconds"))
	m.MaxRefAudioSeconds = int(specInt(patch, "max_ref_audio_seconds"))
	if v, ok := patch["reference_mode"].(string); ok {
		m.ReferenceMode = v
	}
	if v, ok := patch["image_to_image"].(bool); ok {
		m.ImageToImage = v
	}
}

func specInt(patch map[string]any, key string) int64 {
	switch v := patch[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	default:
		return 0
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// ChannelsForModel returns enabled channels bound to the model with their
// upstream model names — dispatch order is decided by the caller.
func (s *ChannelService) ChannelsForModel(ctx context.Context, modelID string) ([]repo.ChannelWithUpstream, error) {
	return s.channels.ForModel(ctx, modelID)
}

// ChannelsForModelAnyState includes disabled channels (admin pin tests).
func (s *ChannelService) ChannelsForModelAnyState(ctx context.Context, modelID string) ([]repo.ChannelWithUpstream, error) {
	return s.channels.ForModelAnyState(ctx, modelID)
}

// Decrypt exposes the upstream key for dispatch.
// Get loads one channel row by id (resume path needs the owning channel).
func (s *ChannelService) Get(ctx context.Context, id string) (*model.Channel, error) {
	return s.channels.Get(ctx, id)
}

func (s *ChannelService) Decrypt(ch model.Channel) string { return s.decrypt(ch.APIKeyEnc) }

// Upstream returns the shared protocol client (dispatch needs it for
// UploadRef/Generate/Download; admin handlers for balance probes).
func (s *ChannelService) Upstream() *upstream.Client { return s.up }

// BumpSuccess forwards local stats updates to the repo.
func (s *ChannelService) BumpSuccess(ctx context.Context, channelID string, credits float64) {
	_ = s.channels.BumpSuccess(ctx, channelID, credits)
}

// --- AES-GCM key encryption ---

const encPrefix = "enc:v1:"

func (s *ChannelService) encrypt(plain string) (string, error) {
	block, err := aes.NewCipher(s.secret)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	return encPrefix + base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

func (s *ChannelService) decrypt(stored string) string {
	if !strings.HasPrefix(stored, encPrefix) {
		return stored // plaintext rows (e.g. seeded by hand)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return ""
	}
	block, err := aes.NewCipher(s.secret)
	if err != nil {
		return ""
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return ""
	}
	if len(raw) < gcm.NonceSize() {
		return ""
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return ""
	}
	return string(plain)
}
