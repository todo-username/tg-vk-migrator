package telegram

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"mime"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/downloader/fileref"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

const (
	historyBatchSize = 100 // максимум, который отдаёт messages.getHistory за один запрос
	reconnectDelay   = 15 * time.Second
)

// ErrNotAuthorized возвращается, если файл сессии не содержит авторизованного пользователя.
var ErrNotAuthorized = errors.New("telegram session is not authorized: run ./create_session first")

type Client struct {
	mtproto    *telegram.Client
	log        logger.Logger
	downloader *downloader.Downloader

	mu        sync.RWMutex
	api       *tg.Client
	lastErr   error
	ready     chan struct{} // закрывается после первой попытки подключения
	readyOnce sync.Once

	channelsMu sync.Mutex
	channels   map[int64]*channelInfo
	storiesMu  sync.Mutex
	stories    map[int64]*storyCatalog

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type Message struct {
	MessageID    int
	ChannelReply domain.TelegramMessageRef
	PreviewURL   string
	GroupedID    int64
	Carousel     bool
	Text         string
	Date         time.Time
	Media        []Media
	Poll         *Poll
	Replies      []Message
}

// Media описывает медиа сообщения.
// Сам файл скачивается позже через DownloadMedia по (channelID, MessageID): file_reference в Telegram протухает, поэтому хранить его в БД бессмысленно.
type Media struct {
	MessageID int
	Index     int // Для обычного медиа — 0, для блоков форматированного сообщения — позиция с единицы.
	Type      string
}

type Poll struct {
	Question         string   `json:"question"`
	Options          []string `json:"options"`
	AllowMultiple    bool     `json:"allow_multiple"`
	Anonymous        bool     `json:"anonymous"`
	RevotingDisabled bool     `json:"revoting_disabled,omitempty"`
	Quiz             bool     `json:"quiz,omitempty"`
	EndDate          int64    `json:"end_date,omitempty"`
}

type DownloadedFile struct {
	Type       string
	Data       []byte
	FileName   string
	MimeType   string
	Audio      AudioMetadata
	RoundVideo bool
}

type AudioMetadata struct {
	Voice           bool
	DurationSeconds int
	Title           string
	Performer       string
	Source          string
}

func NewClient(sessionStorage session.Storage, apiID int, apiHash string, rateLimiter *ratelimiter.RateLimiter, log logger.Logger) (*Client, error) {
	if apiID == 0 || apiHash == "" {
		return nil, errors.New("telegram api_id and api_hash are required")
	}

	if sessionStorage == nil {
		return nil, errors.New("session storage is required")
	}

	if rateLimiter == nil {
		return nil, errors.New("rate limiter is required")
	}

	if log == nil {
		return nil, errors.New("logger is required")
	}

	c := &Client{
		log:        log,
		downloader: downloader.NewDownloader(),
		ready:      make(chan struct{}),
		channels:   make(map[int64]*channelInfo),
	}

	c.mtproto = telegram.NewClient(apiID, apiHash, telegram.Options{
		SessionStorage: sessionStorage,
		Middlewares:    []telegram.Middleware{telegramRateLimit(rateLimiter, log)},
	})

	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel

	c.wg.Add(1)
	go c.run(ctx)

	return c, nil
}

// CheckSessionFile проверяет, что файл сессии существует и является обычным файлом.
// Частая ошибка: docker создаёт на месте отсутствующего файла директорию.
func CheckSessionFile(path string) error {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return fmt.Errorf("session file %s not found: run ./create_session first", path)
	}

	if err != nil {
		return fmt.Errorf("session file %s: %w", path, err)
	}

	if info.IsDir() {
		return fmt.Errorf("session file %s is a directory (probably created by docker volume mount); remove it and run ./create_session", path)
	}

	if info.Size() == 0 {
		return fmt.Errorf("session file %s is empty: run ./create_session first", path)
	}

	return nil
}

func (c *Client) markReady() {
	c.readyOnce.Do(func() { close(c.ready) })
}

func (c *Client) setState(api *tg.Client, err error) {
	c.mu.Lock()
	c.api = api
	c.lastErr = err
	c.mu.Unlock()
	c.markReady()
}

// run держит MTProto-соединение и переподключается при обрыве.
func (c *Client) run(ctx context.Context) {
	defer c.wg.Done()

	for {
		err := c.mtproto.Run(ctx, func(ctx context.Context) error {
			status, err := c.mtproto.Auth().Status(ctx)
			if err != nil {
				return fmt.Errorf("auth status: %w", err)
			}

			if !status.Authorized || status.User == nil {
				return ErrNotAuthorized
			}

			c.log.Info("MTProto connected",
				"user_id", status.User.ID,
				"username", status.User.Username)

			c.setState(c.mtproto.API(), nil)
			<-ctx.Done()

			return ctx.Err()
		})

		if ctx.Err() != nil {
			return
		}

		if err == nil {
			err = errors.New("MTProto connection closed")
		}

		c.log.Error("MTProto client stopped", "error", err)
		c.setState(nil, err)

		// Без авторизации переподключение не поможет.
		if errors.Is(err, ErrNotAuthorized) {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(reconnectDelay):
		}
	}
}

func (c *Client) getAPI(ctx context.Context) (*tg.Client, error) {
	select {
	case <-c.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.api == nil {
		if c.lastErr != nil {
			return nil, fmt.Errorf("MTProto client is not connected: %w", c.lastErr)
		}

		return nil, errors.New("MTProto client is not connected")
	}

	return c.api, nil
}

// WaitReady ждёт подключения и возвращает ошибку, если авторизоваться не удалось.
func (c *Client) WaitReady(ctx context.Context) error {
	_, err := c.getAPI(ctx)

	return err
}

func (c *Client) Close() {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
}

func (c *Client) call(ctx context.Context, fn func(api *tg.Client) error) error {
	api, err := c.getAPI(ctx)
	if err != nil {
		return err
	}

	return fn(api)
}

type messageRequestSource string

const (
	mediaMetadataSource     messageRequestSource = "media_metadata"
	fileReferenceSource     messageRequestSource = "file_reference_refresh"
	postCommentSource       messageRequestSource = "post_comment_check"
	backgroundCommentSource messageRequestSource = "background_comment_sync"
	otherCommentSource      messageRequestSource = "other_comment_check"
)

type messageRequestSourceKey struct{}

// WithCommentThreadSource отмечает, зачем запрашиваются данные ветки комментариев.
func WithCommentThreadSource(ctx context.Context, background bool) context.Context {
	source := postCommentSource
	if background {
		source = backgroundCommentSource
	}
	return context.WithValue(ctx, messageRequestSourceKey{}, source)
}

type messageRequestStats struct {
	LogicalRequests int `json:"logical_requests"`
	RPCAttempts     int `json:"rpc_attempts"`
	FloodWaits      int `json:"flood_waits"`
}

func telegramRateLimit(limiter *ratelimiter.RateLimiter, log logger.Logger) telegram.MiddlewareFunc {
	return func(next tg.Invoker) telegram.InvokeFunc {
		type rpcStats struct {
			requests, floodWaits int
			waitTotal            time.Duration
		}
		var mu sync.Mutex
		stats := make(map[string]rpcStats)
		total := rpcStats{}
		messageStats := make(map[messageRequestSource]messageRequestStats)
		multiplier, recentWaits, successes := 1, 0, 0
		var repliesLimited bool
		var backgroundInterval time.Duration
		var nextBackground time.Time
		backgroundRPC := make(chan struct{}, 1)
		waitBackground := func(ctx context.Context) error {
			for {
				if err := ctx.Err(); err != nil {
					return err
				}

				mu.Lock()
				delay := time.Until(nextBackground)
				mu.Unlock()
				if delay <= 0 {

					return nil
				}

				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()

					return ctx.Err()
				}
			}
		}
		const recoverySuccesses = 32
		const repliesRecoverySuccesses = 64

		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			var method string
			if schema, ok := input.(interface{ TypeName() string }); ok {
				method = schema.TypeName()
			} else {
				method = fmt.Sprintf("%T", input)
			}

			var source messageRequestSource
			if _, ok := input.(*tg.ChannelsGetMessagesRequest); ok {
				source, _ = ctx.Value(messageRequestSourceKey{}).(messageRequestSource)
				if source == "" {
					source = otherCommentSource
				}
			}

			if source == backgroundCommentSource {
				select {
				case backgroundRPC <- struct{}{}:
					defer func() { <-backgroundRPC }()
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			for attempt := 0; ; attempt++ {
				if source == backgroundCommentSource {
					if err := waitBackground(ctx); err != nil {
						return err
					}
				}

				if err := limiter.Wait(ctx); err != nil {
					return err
				}

				mu.Lock()
				current := stats[method]
				current.requests++
				stats[method] = current
				total.requests++
				reportMessages := false
				if source != "" {
					counts := messageStats[source]
					if attempt == 0 {
						counts.LogicalRequests++
					}
					counts.RPCAttempts++
					messageStats[source] = counts
					reportMessages = current.requests%100 == 0
				}
				mu.Unlock()

				err := next.Invoke(ctx, input, output)
				delay, limited := tgerr.AsFloodWait(err)
				if limited {
					limiter.Pause(delay)
				}

				mu.Lock()
				current = stats[method]
				if source == backgroundCommentSource {
					// Интервал действует и после ожидания в общем ограничителе.
					if limited {
						backgroundInterval = max(backgroundInterval, delay)
					}

					nextBackground = time.Now().Add(backgroundInterval)
				}

				if limited {
					current.floodWaits++
					current.waitTotal += delay
					stats[method] = current
					total.floodWaits++
					total.waitTotal += delay
					recentWaits++
					successes = 0

					repliesLimited = repliesLimited || method == "messages.getReplies"
					if (repliesLimited || recentWaits > 1) && multiplier < 4 {
						multiplier *= 2
						limiter.SetIntervalMultiplier(multiplier)
					}
				} else if err == nil && recentWaits > 0 && (!repliesLimited || method == "messages.getReplies") {
					// Успехи других методов не подтверждают восстановление лимита getReplies.
					recovery := recoverySuccesses
					if repliesLimited {
						recovery = repliesRecoverySuccesses
					}

					successes++
					if successes == recovery {
						// После серии отказов возвращаем частоту постепенно.
						multiplier, successes = max(1, multiplier/2), 0
						if multiplier == 1 {
							recentWaits, repliesLimited = 0, false
						}
						limiter.SetIntervalMultiplier(multiplier)
					}
				}

				var messageSnapshot map[messageRequestSource]messageRequestStats
				if source != "" && limited {
					counts := messageStats[source]
					counts.FloodWaits++
					messageStats[source] = counts
				}
				if reportMessages || (limited && source != "") {
					messageSnapshot = maps.Clone(messageStats)
				}
				session := total
				rateFactor := multiplier
				mu.Unlock()

				if !limited {
					if messageSnapshot != nil {
						log.Info("Telegram channels.getMessages totals", "sources", messageSnapshot)
					}
					return err
				}

				fields := []any{"method", method, "duration", delay,
					"requests", current.requests, "flood_waits", current.floodWaits, "wait_total", current.waitTotal.String(),
					"session_requests", session.requests, "session_flood_waits", session.floodWaits,
					"session_wait_total", session.waitTotal.String(), "interval_multiplier", rateFactor}
				if messageSnapshot != nil {
					fields = append(fields, "source", source, "sources", messageSnapshot)
				}
				log.Warn("Telegram FLOOD_WAIT", fields...)
			}
		}
	}
}

// RawChannelID переводит Bot-API ID канала (-100XXXXXXXXXX) в MTProto ID (XXXXXXXXXX).
func RawChannelID(channelID int64) int64 {
	const prefix = 1_000_000_000_000
	if channelID <= -prefix {
		return -channelID - prefix
	}

	if channelID < 0 {
		return -channelID
	}

	return channelID
}

type channelInfo struct {
	input        *tg.InputChannel
	title        string
	username     string
	discussionID int64
}

// ResolveChannel находит канал среди диалогов пользователя (включая архив) и возвращает его с access_hash.
func (c *Client) ResolveChannel(ctx context.Context, channelID int64) (*tg.InputChannel, error) {
	rawID := RawChannelID(channelID)

	c.channelsMu.Lock()
	defer c.channelsMu.Unlock()

	if ch, ok := c.channels[rawID]; ok {
		return ch.input, nil
	}

	// Основной список (без folder_id) и архив (folder_id = 1): архивные чаты messages.getDialogs без folder_id не возвращает.
	for _, folder := range []int{-1, 1} {
		if err := c.loadDialogs(ctx, folder); err != nil {
			return nil, err
		}

		if ch, ok := c.channels[rawID]; ok {
			c.log.Info("Telegram channel resolved",
				"channel_id", channelID,
				"title", ch.title,
				"username", ch.username)

			return ch.input, nil
		}
	}

	return nil, fmt.Errorf("channel %d (raw id %d) not found among dialogs of the session account "+
		"(the account must be a member of the channel). Channels available to the account: %s",
		channelID, rawID, c.describeChannels())
}

func (c *Client) loadDialogs(ctx context.Context, folder int) error {
	api, err := c.getAPI(ctx)
	if err != nil {
		return err
	}

	q := dialogs.NewQueryBuilder(api).GetDialogs().BatchSize(100)
	if folder >= 0 {
		q = q.FolderID(folder)
	}

	iter := q.Iter()
	for iter.Next(ctx) {
		elem := iter.Value()
		peer, ok := elem.Peer.(*tg.InputPeerChannel)
		if !ok {
			continue
		}

		info := &channelInfo{
			input: &tg.InputChannel{ChannelID: peer.ChannelID, AccessHash: peer.AccessHash},
		}
		if ch, ok := elem.Entities.Channel(peer.ChannelID); ok {
			info.title = ch.Title
			info.username = ch.Username
		}
		c.channels[peer.ChannelID] = info
	}

	if err := iter.Err(); err != nil {
		return fmt.Errorf("failed to iterate dialogs: %w", err)
	}

	return nil
}

func (c *Client) describeChannels() string {
	if len(c.channels) == 0 {
		return "none"
	}

	ids := make([]int64, 0, len(c.channels))
	for id := range c.channels {
		ids = append(ids, id)
	}

	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		ch := c.channels[id]
		desc := fmt.Sprintf("%d %q", -1_000_000_000_000-id, ch.title)

		if ch.username != "" {
			desc += " @" + ch.username
		}
		parts = append(parts, desc)
	}

	return strings.Join(parts, "; ")
}

func inputPeer(ch *tg.InputChannel) *tg.InputPeerChannel {
	return &tg.InputPeerChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash}
}

// Если minID > 0, возвращаются только сообщения с ID > minID.
// Сообщения возвращаются в хронологическом порядке (по возрастанию ID).
func (c *Client) GetChannelHistory(ctx context.Context, channelID int64, minID int) ([]Message, error) {
	ch, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}

	peer := inputPeer(ch)

	c.log.Info("Fetching channel history via MTProto",
		"channel_id", channelID,
		"min_id", minID)

	var all []Message
	offsetID := 0
	for {
		var resp tg.MessagesMessagesClass
		err := c.call(ctx, func(api *tg.Client) error {
			var err error
			resp, err = api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
				Peer:     peer,
				OffsetID: offsetID,
				Limit:    historyBatchSize,
				MinID:    minID,
			})

			return err
		})
		if err != nil {
			return nil, fmt.Errorf("failed to get history (offset_id=%d): %w", offsetID, err)
		}

		raw := rawMessages(resp)
		if len(raw) == 0 {
			break
		}

		lowest := offsetID
		for _, m := range raw {
			id := m.GetID()
			if lowest == 0 || id < lowest {
				lowest = id
			}
		}

		all = append(all, c.convertMessages(resp)...)

		c.log.Info("History page fetched",
			"channel_id", channelID,
			"page_size", len(raw),
			"total", len(all))

		if lowest <= minID+1 || lowest == offsetID {
			break
		}
		offsetID = lowest
	}

	sort.Slice(all, func(i, j int) bool { return all[i].MessageID < all[j].MessageID })

	return all, nil
}

type CommentAuthor struct {
	Name     string
	Username string
}

type Comment struct {
	Message
	Author                 CommentAuthor
	ReplyToID              int
	DiscussionID           int64
	SenderChannelID        int64
	ForwardedChannelPostID int
	ChannelTitle           string
}

// GetComments читает ветку поста вместе с профилями авторов из ответа Telegram.
func (c *Client) GetComments(ctx context.Context, channelID int64, messageID int) ([]Comment, error) {
	ch, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}

	c.channelsMu.Lock()
	channelTitle := c.channels[ch.ChannelID].title
	linked := c.channels[ch.ChannelID].discussionID
	c.channelsMu.Unlock()

	var result []Comment
	titles := make(map[int64]string)
	offsetID := 0
	rowsRead, exactTotal := 0, 0
	for {
		page, err := c.getReplies(ctx, inputPeer(ch), messageID, offsetID, historyBatchSize)
		if err != nil {
			return nil, err
		}

		modified, ok := page.AsModified()
		if !ok {
			return nil, fmt.Errorf("unexpected getReplies response for message %d: %T", messageID, page)
		}

		raw := modified.GetMessages()
		if len(raw) == 0 {
			break
		}

		authors := commentAuthors(modified)
		for id, author := range authors.channels {
			if author.Name != "" {
				titles[RawChannelID(id)] = author.Name
			}
		}

		if title := authors.channels[ch.ChannelID].Name; title != "" {
			channelTitle = title
		}

		lowest := 0
		for _, mc := range raw {
			id := mc.GetID()
			if id <= 0 || (offsetID != 0 && id >= offsetID) {
				continue
			}

			if lowest == 0 || id < lowest {
				lowest = id
			}

			rowsRead++
			if reply, ok := convertComment(mc, ch.ChannelID, authors); ok {
				result = append(result, reply)
			}
		}

		if lowest == 0 {
			return nil, fmt.Errorf("getReplies for message %d did not advance past offset %d", messageID, offsetID)
		}

		// Если точный счётчик хотя бы одной страницы не совпал, читаем до пустой страницы.
		counted, ok := page.(interface {
			GetCount() int
			GetInexact() bool
		})
		switch {
		case !ok || counted.GetInexact():
			exactTotal = 0
		case offsetID == 0:
			exactTotal = counted.GetCount()
		case counted.GetCount() != exactTotal:
			exactTotal = 0
		}

		if exactTotal > 0 && rowsRead == exactTotal {
			break
		}

		offsetID = lowest
	}

	// Название группы берём из профилей во всех страницах ветки, а ID — из метаданных исходного канала.
	groupTitle := titles[linked]
	if linked > 0 && groupTitle == "" {
		c.channelsMu.Lock()
		if group := c.channels[linked]; group != nil {
			groupTitle = group.title
		}
		c.channelsMu.Unlock()
	}

	if groupTitle == "" && linked > 0 && slices.ContainsFunc(result, func(reply Comment) bool {
		return reply.SenderChannelID == linked
	}) {
		if _, _, err := c.fullChannel(ctx, ch); err != nil {
			return nil, err
		}

		c.channelsMu.Lock()
		if group := c.channels[linked]; group != nil {
			groupTitle = group.title
		}
		c.channelsMu.Unlock()
	}

	if groupTitle != "" {
		groupTitle = discussionCommentTitle(groupTitle)
	}

	for i := range result {
		result[i].ChannelTitle = channelTitle
		switch sender := result[i].SenderChannelID; {
		case sender == ch.ChannelID && channelTitle != "":
			result[i].Author = CommentAuthor{Name: channelTitle}
		case sender > 0 && sender == linked:
			result[i].Author = CommentAuthor{Name: groupTitle}
			result[i].ChannelTitle = groupTitle
		}
	}

	sort.Slice(result, func(i, j int) bool { return result[i].MessageID < result[j].MessageID })

	return result, nil
}

func discussionCommentTitle(title string) string {
	name := strings.TrimRightFunc(title, unicode.IsSpace)
	if len(name) >= len("чат") {
		start := len(name) - len("чат")
		previous, _ := utf8.DecodeLastRuneInString(name[:start])
		if strings.EqualFold(name[start:], "чат") && !unicode.IsLetter(previous) && !unicode.IsNumber(previous) && previous != '_' {
			return title
		}
	}

	return name + " чат"
}

func (c *Client) getReplies(ctx context.Context, peer tg.InputPeerClass, messageID, offsetID, limit int) (tg.MessagesMessagesClass, error) {
	var resp tg.MessagesMessagesClass
	err := c.call(ctx, func(api *tg.Client) error {
		var err error
		resp, err = api.MessagesGetReplies(ctx, &tg.MessagesGetRepliesRequest{
			Peer: peer, MsgID: messageID, OffsetID: offsetID, Limit: limit,
		})

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get replies for message %d: %w", messageID, err)
	}

	return resp, nil
}

type commentAuthorProfiles struct {
	users    map[int64]CommentAuthor
	channels map[int64]CommentAuthor
}

func commentAuthors(page tg.ModifiedMessagesMessages) commentAuthorProfiles {
	authors := commentAuthorProfiles{
		users:    make(map[int64]CommentAuthor),
		channels: make(map[int64]CommentAuthor),
	}
	for _, raw := range page.GetUsers() {
		if user, ok := raw.(*tg.User); ok {
			authors.users[user.ID] = CommentAuthor{
				Name:     strings.TrimSpace(user.FirstName + " " + user.LastName),
				Username: activeUsername(user.Username, user.Usernames),
			}
		}
	}

	for _, raw := range page.GetChats() {
		if channel, ok := raw.(*tg.Channel); ok {
			authors.channels[channel.ID] = CommentAuthor{
				Name: channel.Title, Username: activeUsername(channel.Username, channel.Usernames),
			}
		}
	}

	return authors
}

func activeUsername(primary string, aliases []tg.Username) string {
	if primary != "" {
		return primary
	}

	for _, alias := range aliases {
		if alias.Active {
			return alias.Username
		}
	}

	return ""
}

// commentSenderChannelID повторяет правило TDLib: без from_id отправителем сообщения считается его peer.
func commentSenderChannelID(message *tg.Message) int64 {
	from, explicit := message.GetFromID()
	if !explicit {
		from = message.PeerID
	}

	if sender, ok := from.(*tg.PeerChannel); ok && sender != nil {
		return RawChannelID(sender.ChannelID)
	}

	return 0
}

func convertComment(raw tg.MessageClass, channelID int64, authors commentAuthorProfiles) (Comment, bool) {
	m, ok := raw.(*tg.Message)
	if !ok {
		return Comment{}, false
	}

	reply := Comment{Message: convertMessage(m)}
	if reply.Text == "" && len(reply.Media) == 0 && reply.Poll == nil {
		return Comment{}, false
	}

	discussion, _ := m.PeerID.(*tg.PeerChannel)
	if discussion != nil {
		reply.DiscussionID = discussion.ChannelID
	}

	if header, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok {
		parentPeer, explicit := header.GetReplyToPeerID()
		parentChannel, _ := parentPeer.(*tg.PeerChannel)
		if !explicit || (discussion != nil && parentChannel != nil && parentChannel.ChannelID == discussion.ChannelID) {
			reply.ReplyToID, _ = header.GetReplyToMsgID()
		}
	}

	reply.ForwardedChannelPostID = forwardedChannelPost(m, channelID)
	from, hasSender := m.GetFromID()
	reply.SenderChannelID = commentSenderChannelID(m)

	if !hasSender && discussion != nil && discussion.ChannelID != channelID {
		// У сообщения от имени группы без from_id сохраняется прежнее оформление автора.
		return reply, true
	}

	if sender, ok := from.(*tg.PeerChannel); ok &&
		(sender.ChannelID == channelID || (discussion != nil && sender.ChannelID == discussion.ChannelID)) {
		return reply, true
	}

	switch sender := from.(type) {
	case *tg.PeerUser:
		reply.Author = authors.users[sender.UserID]
	case *tg.PeerChannel:
		reply.Author = authors.channels[sender.ChannelID]
	}

	if reply.Author.Name == "" {
		reply.Author.Name = "Пользователь"
	}

	return reply, true
}

func rawMessages(response tg.MessagesMessagesClass) []tg.MessageClass {
	if response == nil {
		return nil
	}

	modified, ok := response.AsModified()
	if !ok {
		return nil
	}

	return modified.GetMessages()
}

func (c *Client) convertMessages(resp tg.MessagesMessagesClass) []Message {
	var messages []Message

	for _, msg := range rawMessages(resp) {
		m, ok := msg.(*tg.Message)
		if !ok {
			continue
		}

		messages = append(messages, convertMessage(m))
	}

	return messages
}

func channelReplyTarget(m *tg.Message) domain.TelegramMessageRef {
	header, ok := m.ReplyTo.(*tg.MessageReplyHeader)
	if !m.Post || !ok {
		return domain.TelegramMessageRef{}
	}

	messageID, _ := header.GetReplyToMsgID()
	peer := m.PeerID
	if explicitPeer, ok := header.GetReplyToPeerID(); ok {
		peer = explicitPeer
	}

	if channel, ok := peer.(*tg.PeerChannel); ok && channel.ChannelID > 0 && messageID > 0 {
		return domain.TelegramMessageRef{ChannelID: channel.ChannelID, MessageID: messageID}
	}

	return domain.TelegramMessageRef{}
}

func convertMessage(m *tg.Message) Message {
	message := Message{
		MessageID:    m.ID,
		ChannelReply: channelReplyTarget(m),
		Text:         renderText(m.Message, m.Entities),
		Date:         time.Unix(int64(m.Date), 0).UTC(),
	}
	if gid, ok := m.GetGroupedID(); ok {
		message.GroupedID = gid
	}

	if replies, ok := m.GetReplies(); ok && replies.Comments && replies.Replies > 0 {
		message.Replies = make([]Message, 0, replies.Replies)
	}

	switch media := m.Media.(type) {
	case *tg.MessageMediaPhoto:
		if _, ok := media.Photo.(*tg.Photo); ok {
			message.Media = append(message.Media, Media{MessageID: m.ID, Type: "photo"})
		}
	case *tg.MessageMediaDocument:
		if doc, ok := media.Document.(*tg.Document); ok {
			message.Media = append(message.Media, Media{MessageID: m.ID, Type: documentType(doc)})
		}
	case *tg.MessageMediaWebPage:
		if page, ok := media.Webpage.(*tg.WebPage); ok {
			if !containsWebURL(message.Text, page.URL) {
				message.Text = joinText(message.Text, page.URL)
			}

			if media.Manual {
				message.PreviewURL = page.URL
			}
		}
	case *tg.MessageMediaPoll:
		poll := media.Poll
		options := make([]string, 0, len(poll.Answers))

		for _, ans := range poll.Answers {
			answer := ans.GetText()
			options = append(options, renderText(answer.Text, answer.Entities))
		}

		endDate, hasEndDate := poll.GetCloseDate()
		if period, ok := poll.GetClosePeriod(); !hasEndDate && ok && period > 0 {
			endDate = m.Date + period
		}

		message.Poll = &Poll{
			EndDate:          int64(endDate),
			Question:         renderText(poll.Question.Text, poll.Question.Entities),
			Options:          options,
			AllowMultiple:    poll.MultipleChoice,
			Anonymous:        !poll.PublicVoters,
			RevotingDisabled: poll.RevotingDisabled,
			Quiz:             poll.Quiz,
		}
	}

	if rich, ok := m.GetRichMessage(); ok {
		var content richContent
		message.Text = joinText(message.Text, content.blocks(rich.Blocks, "\n\n"))
		message.Carousel = content.carousel
		for i, attachment := range content.attachments {
			kind := "document"
			if attachment.photo {
				kind = "photo"
			} else if media, ok := attachment.telegramMedia(rich).(*tg.MessageMediaDocument); ok {
				kind = documentType(media.Document.(*tg.Document))
			}
			message.Media = append(message.Media, Media{MessageID: m.ID, Index: i + 1, Type: kind})
		}
	}

	return message
}

func documentType(doc *tg.Document) string {
	if doc.MimeType == "application/x-tgsticker" {
		return "tgs"
	}

	for _, attr := range doc.Attributes {
		if name, ok := attr.(*tg.DocumentAttributeFilename); ok && strings.HasSuffix(strings.ToLower(name.FileName), ".tgs") {
			return "tgs"
		}
	}

	if doc.MimeType == "image/gif" {
		return "animation"
	}

	if doc.MimeType == "video/mp4" {
		for _, attr := range doc.Attributes {
			if _, ok := attr.(*tg.DocumentAttributeAnimated); ok {
				return "animation"
			}
		}
	}

	if doc.MimeType == "video/webm" || doc.MimeType == "image/webp" {
		for _, attr := range doc.Attributes {
			if _, ok := attr.(*tg.DocumentAttributeSticker); !ok {
				continue
			}

			if doc.MimeType == "video/webm" {
				return "animation"
			}

			return "photo"
		}
	}

	if doc.MimeType == "video/webm" {
		return "video"
	}

	for _, attr := range doc.Attributes {
		switch attr.(type) {
		case *tg.DocumentAttributeVideo:
			return "video"
		case *tg.DocumentAttributeAudio:
			return "audio"
		case *tg.DocumentAttributeSticker, *tg.DocumentAttributeAnimated:
			return "document"
		}
	}

	if strings.HasPrefix(doc.MimeType, "audio/") {
		return "audio"
	}

	return "document"
}

func (m Message) HasComments() bool { return m.Replies != nil }

// DownloadMedia получает сообщение и скачивает одно вложение.
func (c *Client) DownloadMedia(ctx context.Context, channelID int64, messageID, index int, maxSize int64) (*DownloadedFile, error) {
	return c.PostMediaDownloader(channelID, []int{messageID})(ctx, messageID, index, maxSize)
}

// PostMediaDownloader лениво читает метаданные вложений одного поста.
// Вызывать последовательно и хранить только на время обработки поста.
func (c *Client) PostMediaDownloader(channelID int64, messageIDs []int) func(context.Context, int, int, int64) (*DownloadedFile, error) {
	var messages map[int]*tg.Message
	return func(ctx context.Context, messageID, index int, maxSize int64) (*DownloadedFile, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if messages == nil {
			loaded := make(map[int]*tg.Message, len(messageIDs))
			ids := make([]int, 0, len(messageIDs))
			for _, id := range messageIDs {
				if _, exists := loaded[id]; !exists {
					ids = append(ids, id)
					loaded[id] = nil
				}
			}
			for batch := range slices.Chunk(ids, historyBatchSize) {
				raw, err := c.getChannelMessages(ctx, channelID, batch, mediaMetadataSource)
				if err != nil {
					return nil, err
				}
				for _, item := range raw {
					if msg, ok := item.(*tg.Message); ok && slices.Contains(batch, msg.ID) {
						loaded[msg.ID] = msg
					}
				}
			}
			messages = loaded
		}

		msg := messages[messageID]
		if msg == nil {
			return nil, fmt.Errorf("message %d not found (deleted?)", messageID)
		}
		return c.downloadMessageMedia(ctx, channelID, msg, index, maxSize, func(ctx context.Context) (*tg.Message, error) {
			raw, err := c.getChannelMessages(ctx, channelID, []int{messageID}, fileReferenceSource)
			if err != nil {
				return nil, err
			}
			for _, item := range raw {
				if fresh, ok := item.(*tg.Message); ok && fresh.ID == messageID {
					return fresh, nil
				}
			}

			return nil, fmt.Errorf("message %d not found (deleted?)", messageID)
		})
	}
}

func (c *Client) downloadMessageMedia(ctx context.Context, channelID int64, msg *tg.Message, index int, maxSize int64, reload func(context.Context) (*tg.Message, error)) (*DownloadedFile, error) {
	media, err := messageMediaAt(msg, index)
	if err != nil {
		return nil, err
	}

	return c.downloadMedia(ctx, c.downloadMediaMessage(msg, media, channelID), maxSize, func(ctx context.Context) (tg.MessageMediaClass, error) {
		fresh, err := reload(ctx)
		if err != nil {
			return nil, err
		}
		return messageMediaAt(fresh, index)
	})
}

type CommentThread struct {
	MessageID   int
	ReplyCount  int
	LastReplyID int
}

func (c *Client) GetCommentThreads(ctx context.Context, channelID int64, messageIDs []int) (map[int]CommentThread, error) {
	source, ok := ctx.Value(messageRequestSourceKey{}).(messageRequestSource)
	if !ok {
		source = otherCommentSource
	}
	threads := make(map[int]CommentThread)
	for batch := range slices.Chunk(messageIDs, historyBatchSize) {
		messages, err := c.getChannelMessages(ctx, channelID, batch, source)
		if err != nil {
			return nil, err
		}

		for _, raw := range messages {
			message, ok := raw.(*tg.Message)
			if !ok {
				continue
			}

			replies, ok := message.GetReplies()
			if !ok || !replies.Comments {
				continue
			}

			// Метаданные ветки дают точный ID для оформления подписей при чтении ответов.
			if linked, ok := replies.GetChannelID(); ok && linked != 0 {
				c.channelsMu.Lock()
				if channel := c.channels[RawChannelID(channelID)]; channel != nil {
					channel.discussionID = RawChannelID(linked)
				}
				c.channelsMu.Unlock()
			}

			threads[message.ID] = CommentThread{
				MessageID: message.ID, ReplyCount: replies.Replies, LastReplyID: replies.MaxID,
			}
		}
	}

	return threads, nil
}

func (c *Client) getChannelMessages(ctx context.Context, channelID int64, messageIDs []int, source messageRequestSource) ([]tg.MessageClass, error) {
	ch, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}

	ids := make([]tg.InputMessageClass, 0, len(messageIDs))
	for _, id := range messageIDs {
		ids = append(ids, &tg.InputMessageID{ID: id})
	}

	var resp tg.MessagesMessagesClass
	err = c.call(ctx, func(api *tg.Client) error {
		var err error
		resp, err = api.ChannelsGetMessages(context.WithValue(ctx, messageRequestSourceKey{}, source), &tg.ChannelsGetMessagesRequest{
			Channel: ch,
			ID:      ids,
		})

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get channel messages %v: %w", messageIDs, err)
	}

	return rawMessages(resp), nil
}

// DownloadCommentMedia получает свежую ссылку на файл из ветки канала.
func (c *Client) DownloadCommentMedia(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*DownloadedFile, error) {
	load := func(ctx context.Context) (*tg.Message, error) {
		return c.getCommentMessage(ctx, channelID, threadID, commentID)
	}
	msg, err := load(ctx)
	if err != nil {
		return nil, err
	}

	return c.downloadMessageMedia(ctx, channelID, msg, 0, maxSize, load)
}

func (c *Client) DownloadCommentAttachments(ctx context.Context, channelID int64, threadID, commentID, limit int, maxSize int64, upload func(*DownloadedFile) error) error {
	return c.VisitCommentAttachments(ctx, channelID, threadID, commentID, limit, maxSize, func(download func() (*DownloadedFile, error)) error {
		file, err := download()
		if err != nil {
			return err
		}

		return upload(file)
	})
}

type commentPhotoPin struct {
	messageID, position int
	id                  int64
}

// WithCommentPhotoPin привязывает проверку к метаданным, из которых будет скачан файл.
func WithCommentPhotoPin(ctx context.Context, messageID, position int, id int64) context.Context {
	return context.WithValue(ctx, commentPhotoPin{}, commentPhotoPin{messageID, position, id})
}

// VisitCommentAttachments передаёт позиции по порядку.
// Обработчик синхронно скачивает только нужные вложения.
func (c *Client) VisitCommentAttachments(ctx context.Context, channelID int64, threadID, commentID, limit int, maxSize int64, visit func(download func() (*DownloadedFile, error)) error) error {
	msg, err := c.getCommentMessage(ctx, channelID, threadID, commentID)
	if err != nil {
		return err
	}

	items := convertMessage(msg).Media
	if len(items) == 0 || len(items) > limit {
		return fmt.Errorf("comment %d has %d downloadable attachments (limit %d)", commentID, len(items), limit)
	}

	if pin, ok := ctx.Value(commentPhotoPin{}).(commentPhotoPin); ok && pin.messageID == commentID {
		if pin.position < 0 || pin.position >= len(items) {
			return errors.New("approved comment photo slot is missing")
		}

		media, err := messageMediaAt(msg, items[pin.position].Index)
		if err != nil {
			return err
		}

		if commentMediaPhotoID(media) != pin.id {
			return errors.New("approved comment photo identity changed")
		}
	}

	for _, item := range items {
		if err := visit(func() (*DownloadedFile, error) {
			media, err := messageMediaAt(msg, item.Index)
			if err != nil {
				return nil, err
			}

			return c.downloadMedia(ctx, c.downloadMediaMessage(msg, media, channelID), maxSize, func(ctx context.Context) (tg.MessageMediaClass, error) {
				fresh, err := c.getCommentMessage(ctx, channelID, threadID, commentID)
				if err != nil {
					return nil, err
				}

				return messageMediaAt(fresh, item.Index)
			})
		}); err != nil {
			return err
		}
	}

	return nil
}

type commentSenderChannelKey struct{}

// WithCommentSenderChannel сохраняет проверку отправителя при чтении вложения и обновлении file_reference.
func WithCommentSenderChannel(ctx context.Context, channelID int64) context.Context {
	return context.WithValue(ctx, commentSenderChannelKey{}, channelID)
}

func (c *Client) getCommentMessage(ctx context.Context, channelID int64, threadID, commentID int) (*tg.Message, error) {
	ch, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}

	expected, checkSender := ctx.Value(commentSenderChannelKey{}).(int64)
	discussion := expected
	if checkSender && expected == ch.ChannelID {
		discussion, err = c.LinkedDiscussionID(ctx, ch.ChannelID)
		if err != nil {
			return nil, err
		}
	}

	replies, err := c.getReplies(ctx, inputPeer(ch), threadID, commentID+1, 1)
	if err != nil {
		return nil, err
	}

	for _, reply := range rawMessages(replies) {
		if msg, ok := reply.(*tg.Message); ok && msg.ID == commentID {
			if checkSender {
				peer, peerOK := msg.PeerID.(*tg.PeerChannel)
				if expected <= 0 || !peerOK || peer == nil || discussion <= 0 || RawChannelID(peer.ChannelID) != discussion || commentSenderChannelID(msg) != expected {
					return nil, fmt.Errorf("comment %d of message %d no longer matches the verified sender", commentID, threadID)
				}
			}

			return msg, nil
		}
	}

	return nil, fmt.Errorf("comment %d of message %d not found", commentID, threadID)
}

func (c *Client) downloadMediaMessage(msg *tg.Message, media tg.MessageMediaClass, channelID int64) *tg.Message {
	source := msg.PostAuthor
	if document, ok := media.(*tg.MessageMediaDocument); ok {
		if doc, ok := document.Document.(*tg.Document); ok && documentType(doc) == "audio" && strings.TrimSpace(source) == "" {
			c.channelsMu.Lock()
			if channel := c.channels[RawChannelID(channelID)]; channel != nil {
				source = channel.title
			}
			c.channelsMu.Unlock()
		}
	}

	return &tg.Message{ID: msg.ID, Media: media, PostAuthor: source}
}

func (c *Client) downloadMedia(ctx context.Context, msg *tg.Message, maxSize int64, refresh func(context.Context) (tg.MessageMediaClass, error)) (*DownloadedFile, error) {
	messageID := msg.ID
	var (
		location tg.InputFileLocationClass
		file     = &DownloadedFile{}
	)

	switch media := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		photo, ok := media.Photo.(*tg.Photo)
		if !ok {
			return nil, fmt.Errorf("message %d: photo is empty", messageID)
		}

		return c.downloadPhoto(ctx, messageID, photo, maxSize, refresh)
	case *tg.MessageMediaDocument:
		doc, ok := media.Document.(*tg.Document)
		if !ok {
			return nil, fmt.Errorf("message %d: document is empty", messageID)
		}

		if maxSize > 0 && doc.Size > maxSize {
			return nil, fmt.Errorf("message %d: file is too large (%d bytes, limit %d)", messageID, doc.Size, maxSize)
		}

		location = doc.AsInputDocumentFileLocation("")
		file.Type = documentType(doc)
		file.MimeType = doc.MimeType
		file.FileName = documentFileName(doc, messageID)

		for _, attribute := range doc.Attributes {
			if video, ok := attribute.(*tg.DocumentAttributeVideo); ok && video.RoundMessage {
				file.RoundVideo = true
				break
			}
		}

		if file.Type == "audio" {
			file.Audio = documentAudioMetadata(doc, msg.PostAuthor)
		}
	default:
		return nil, fmt.Errorf("message %d: unsupported media %T", messageID, msg.Media)
	}

	if err := c.downloadFile(ctx, messageID, file, location, maxSize, 20*time.Minute, refresh); err != nil {
		return nil, fmt.Errorf("failed to download media of message %d: %w", messageID, err)
	}

	return file, nil
}

func (c *Client) downloadPhoto(ctx context.Context, messageID int, photo *tg.Photo, maxSize int64, refresh func(context.Context) (tg.MessageMediaClass, error)) (*DownloadedFile, error) {
	sizes := photoDownloadSizes(photo)
	if len(sizes) == 0 {
		return nil, fmt.Errorf("message %d: photo has no downloadable sizes", messageID)
	}

	file := &DownloadedFile{Type: "photo", FileName: fmt.Sprintf("photo_%d.jpg", messageID), MimeType: "image/jpeg"}
	var failure error
	for i, size := range sizes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		location := &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash,
			FileReference: photo.FileReference, ThumbSize: size.kind}
		c.log.Info("Downloading Telegram photo size", "message_id", messageID, "size_type", size.kind,
			"width", size.width, "height", size.height, "alternative", i > 0)

		err := c.downloadFile(ctx, messageID, file, location, maxSize, 45*time.Second, refresh)
		if i > 0 {
			c.log.Info("Telegram photo alternative finished", "message_id", messageID, "size_type", size.kind, "error", err)
		}

		if err == nil {
			return file, nil
		}

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		failure = errors.Join(failure, fmt.Errorf("size %s: %w", size.kind, err))
		if !errors.Is(err, errMediaDownloadTimeout) && !errors.Is(err, errEmptyMediaDownload) &&
			!tgerr.Is(err, "LOCATION_INVALID", "FILE_ID_INVALID") {
			break
		}
	}

	return nil, fmt.Errorf("failed to download media of message %d: %w", messageID, failure)
}

var (
	errMediaDownloadTimeout = errors.New("Telegram media download timed out")
	errEmptyMediaDownload   = errors.New("Telegram returned empty media")
)

func (c *Client) downloadFile(ctx context.Context, messageID int, file *DownloadedFile, location tg.InputFileLocationClass,
	maxSize int64, timeout time.Duration, refresh func(context.Context) (tg.MessageMediaClass, error)) error {
	attempt, cancel := context.WithTimeoutCause(ctx, timeout, errMediaDownloadTimeout)
	defer cancel()

	c.log.Info("Downloading Telegram file", "message_id", messageID, "file_name", file.FileName, "timeout", timeout)
	buf := mediaDownloadBuffer{maxSize: maxSize}
	err := c.call(attempt, func(api *tg.Client) error {
		download := c.downloader.Download(api, location)
		if refresh != nil {
			download.WithRefresh(func(ctx context.Context) (tg.InputFileLocationClass, error) {
				media, err := refresh(ctx)
				if err != nil {
					return nil, err
				}

				return fileref.FromMedia(location, media)
			})
		}

		_, err := download.Stream(attempt, &buf)

		return err
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if context.Cause(attempt) == errMediaDownloadTimeout {
		c.log.Warn("Telegram file download timeout", "message_id", messageID, "file_name", file.FileName, "timeout", timeout)

		return errors.Join(errMediaDownloadTimeout, context.DeadlineExceeded)
	}

	if err != nil {
		return err
	}

	if buf.Len() == 0 {
		return errEmptyMediaDownload
	}

	file.Data = buf.Bytes()
	c.log.Info("File downloaded", "message_id", messageID, "file_name", file.FileName, "size", len(file.Data))

	return nil
}

type mediaDownloadBuffer struct {
	bytes.Buffer
	maxSize int64
}

func (b *mediaDownloadBuffer) Write(data []byte) (int, error) {
	if b.maxSize > 0 && int64(len(data)) > b.maxSize-int64(b.Len()) {
		return 0, fmt.Errorf("download exceeds file size limit of %d bytes", b.maxSize)
	}

	return b.Buffer.Write(data)
}

type photoDownloadSize struct {
	kind          string
	width, height int
}

func photoDownloadSizes(photo *tg.Photo) []photoDownloadSize {
	var sizes []photoDownloadSize
	for _, raw := range photo.Sizes {
		var size photoDownloadSize
		switch v := raw.(type) {
		case *tg.PhotoSize:
			size = photoDownloadSize{v.Type, v.W, v.H}
		case *tg.PhotoSizeProgressive:
			size = photoDownloadSize{v.Type, v.W, v.H}
		}

		if size.kind != "" && size.width > 0 && size.height > 0 {
			sizes = append(sizes, size)
		}
	}

	slices.SortStableFunc(sizes, func(a, b photoDownloadSize) int {
		return cmp.Compare(int64(b.width)*int64(b.height), int64(a.width)*int64(a.height))
	})
	if len(sizes) == 0 {
		return nil
	}

	// Основной вариант выбирается как раньше. Для альтернатив разрешены только крупные варианты с сохранёнными пропорциями.
	result := []photoDownloadSize{sizes[0]}
	for _, size := range sizes[1:] {
		switch size.kind {
		case "x", "y", "w":
			if max(size.width, size.height) >= 800 && !slices.ContainsFunc(result, func(saved photoDownloadSize) bool { return saved.kind == size.kind }) {
				result = append(result, size)
			}
		}
	}

	return result
}

func documentAudioMetadata(doc *tg.Document, source string) AudioMetadata {
	for _, attr := range doc.Attributes {
		if audio, ok := attr.(*tg.DocumentAttributeAudio); ok {
			return AudioMetadata{
				Voice: audio.Voice, DurationSeconds: audio.Duration,
				Title: audio.Title, Performer: audio.Performer, Source: source,
			}
		}
	}

	return AudioMetadata{Source: source}
}

func documentFileName(doc *tg.Document, messageID int) string {
	for _, attr := range doc.Attributes {
		if a, ok := attr.(*tg.DocumentAttributeFilename); ok && a.FileName != "" {
			return a.FileName
		}
	}

	ext := ".bin"
	if exts, _ := mime.ExtensionsByType(doc.MimeType); len(exts) > 0 {
		ext = exts[0]
	}

	switch {
	case strings.HasPrefix(doc.MimeType, "video/"):
		if ext == ".bin" {
			ext = ".mp4"
		}

		return fmt.Sprintf("video_%d%s", messageID, ext)
	case strings.HasPrefix(doc.MimeType, "audio/"):
		return fmt.Sprintf("audio_%d%s", messageID, ext)
	}

	return fmt.Sprintf("file_%d%s", messageID, ext)
}

func (c *Client) ChannelHasUsername(channelID int64, username string) bool {
	return username != "" && strings.EqualFold(c.ChannelUsername(channelID), username)
}

func (c *Client) ChannelUsername(channelID int64) string {
	c.channelsMu.Lock()
	defer c.channelsMu.Unlock()

	if info := c.channels[RawChannelID(channelID)]; info != nil {
		return info.username
	}

	return ""
}

// CommentPhotoID проверяет тип и идентификатор конкретной позиции без скачивания файла.
func (c *Client) CommentPhotoID(ctx context.Context, channelID int64, threadID, messageID, slot int) (int64, error) {
	msg, err := c.getCommentMessage(ctx, channelID, threadID, messageID)
	if err != nil {
		return 0, err
	}

	items := convertMessage(msg).Media
	if slot < 0 || slot >= len(items) {
		return 0, errors.New("comment attachment slot does not exist")
	}

	media, err := messageMediaAt(msg, items[slot].Index)
	if err != nil {
		return 0, err
	}

	if id := commentMediaPhotoID(media); id > 0 {
		return id, nil
	}

	return 0, errors.New("comment attachment is not a photo")
}

func commentMediaPhotoID(media tg.MessageMediaClass) int64 {
	if item, ok := media.(*tg.MessageMediaPhoto); ok {
		if photo, ok := item.Photo.(*tg.Photo); ok {
			return photo.ID
		}
	}

	return 0
}
