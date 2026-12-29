// Package matrix runs Vigilum's Matrix bot: a plain account, with
// end-to-end encryption, that users invite to a room, link to their
// Vigilum account and receive their new articles in.
package matrix

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/commands"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

const (
	settingNextBatch   = "matrix_next_batch"
	settingFilterID    = "matrix_filter_id"
	settingRecoveryKey = "matrix_recovery_key"

	deviceName = "Vigilum"
	// Commands older than this (sent while the bot was down) are ignored.
	maxCommandAge = 10 * time.Minute
)

// Bot is the Matrix bot. Run starts it; it keeps retrying until the context
// ends, so a homeserver outage never stops the rest of Vigilum.
type Bot struct {
	cfg       config.MatrixConfig
	publicURL string
	st        *store.Store
	pickleKey []byte
	log       zerolog.Logger

	cli    *mautrix.Client
	crypto *cryptohelper.CryptoHelper
	proc   *commands.Processor[*Bot]
	cmds   []command

	ready   atomic.Bool
	lastErr atomic.Pointer[startError]
	logins  loginLimiter

	// Rooms joined on invite and not yet greeted: the greeting waits for
	// the join to come back in sync, with the room's state (encryption).
	greetMu sync.Mutex
	toGreet map[id.RoomID]bool

	// Images, when set, adds thumbnails to posted articles.
	Images Images
	// Feeds, when set, lets commands subscribe and mark articles.
	Feeds Feeds
	// Window batches a user's new articles before posting them.
	Window time.Duration

	deliverMu sync.Mutex
	pending   map[int64]map[int64]bool
	// changed are users whose posts are waiting to be brought up to date.
	changed map[int64]bool
	ctx     atomic.Pointer[context.Context]
}

// New prepares the bot; nothing touches the network until Run.
func New(cfg config.MatrixConfig, publicURL string, st *store.Store, pickleKey []byte, log zerolog.Logger) *Bot {
	return &Bot{
		cfg: cfg, publicURL: publicURL, st: st, pickleKey: pickleKey, log: log,
		toGreet: map[id.RoomID]bool{}, logins: loginLimiter{last: map[id.UserID]time.Time{}},
		Window: defaultWindow, pending: map[int64]map[int64]bool{}, changed: map[int64]bool{},
	}
}

// UserID is the bot's Matrix ID.
func (b *Bot) UserID() id.UserID { return id.UserID(b.cfg.UserID) }

// Ready reports whether the bot is logged in and syncing.
func (b *Bot) Ready() bool { return b.ready.Load() }

// runCtx is the context Run was given (nil before Run).
func (b *Bot) runCtx() context.Context {
	if p := b.ctx.Load(); p != nil {
		return *p
	}
	return nil
}

// Run logs in, sets up encryption and syncs until ctx ends.
func (b *Bot) Run(ctx context.Context) {
	b.ctx.Store(&ctx)
	delay := 30 * time.Second
	for {
		err := b.start(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		b.lastErr.Store(&startError{msg: err.Error(), at: time.Now()})
		b.log.Error().Err(err).Dur("retry_in", delay).Msg("Matrix bot failed to start")
		if !sleep(ctx, delay) {
			return
		}
		delay = min(delay*2, 15*time.Minute)
	}
	defer func() {
		if err := b.crypto.Close(); err != nil {
			b.log.Warn().Err(err).Msg("Closing the Matrix crypto store failed")
		}
	}()
	b.lastErr.Store(nil)
	b.ready.Store(true)
	defer b.ready.Store(false)
	b.log.Info().Stringer("user_id", b.cli.UserID).Stringer("device_id", b.cli.DeviceID).Msg("Matrix bot is running")
	go b.publishAll(ctx)

	delay = 5 * time.Second
	for {
		err := b.cli.SyncWithContext(ctx)
		if ctx.Err() != nil {
			return
		}
		b.log.Warn().Err(err).Dur("retry_in", delay).Msg("Matrix sync stopped")
		if !sleep(ctx, delay) {
			return
		}
		delay = min(delay*2, 5*time.Minute)
	}
}

func (b *Bot) start(ctx context.Context) error {
	cli, err := mautrix.NewClient(b.cfg.Homeserver, b.UserID(), "")
	if err != nil {
		return fmt.Errorf("matrix client: %w", err)
	}
	cli.Log = b.log
	cli.Store = syncStore{b.st}
	syncer := mautrix.NewDefaultSyncer()
	cli.Syncer = syncer

	helper, err := cryptohelper.NewCryptoHelper(cli, b.pickleKey, b.st.DB)
	if err != nil {
		return fmt.Errorf("matrix crypto: %w", err)
	}
	localpart, _, err := b.UserID().Parse()
	if err != nil {
		return fmt.Errorf("matrix user id: %w", err)
	}
	// Logs in at every start, keeping the same device (its ID is in the
	// crypto store), so restarts do not pile up devices.
	helper.LoginAs = &mautrix.ReqLogin{
		Type:                     mautrix.AuthTypePassword,
		Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: localpart},
		Password:                 b.cfg.Password,
		InitialDeviceDisplayName: deviceName,
	}
	if err := helper.Init(ctx); err != nil {
		return fmt.Errorf("matrix login and crypto: %w", err)
	}
	cli.Crypto = helper
	b.cli, b.crypto = cli, helper

	if err := b.setUpCrossSigning(ctx); err != nil {
		// Encryption still works; clients just show the bot as unverified.
		b.log.Warn().Err(err).Msg("Matrix bot: cross-signing is not set up")
	}

	b.proc = commands.NewProcessor[*Bot](cli)
	b.proc.Meta = b
	b.registerCommands()

	syncer.OnEventType(event.StateMember, b.onMember)
	syncer.OnEventType(event.EventMessage, b.onMessage)
	syncer.OnEventType(event.StatePowerLevels, b.onPowerLevels)
	syncer.OnEventType(event.EventReaction, b.onReaction)
	syncer.OnEventType(invocationType, b.onInvocation)
	return nil
}

// setUpCrossSigning makes the bot's device verified: the first time it
// creates the cross-signing keys (keeping the recovery key in the
// database), later it signs its device with them again.
func (b *Bot) setUpCrossSigning(ctx context.Context) error {
	mach := b.crypto.Machine()
	keys, err := mach.GetOwnCrossSigningPublicKeys(ctx)
	if err != nil {
		return fmt.Errorf("looking up cross-signing keys: %w", err)
	}
	recoveryKey := b.cfg.RecoveryKey
	if recoveryKey == "" {
		if recoveryKey, _, err = b.st.GetSetting(ctx, settingRecoveryKey); err != nil {
			return err
		}
	}
	if keys == nil {
		key, _, err := mach.GenerateAndUploadCrossSigningKeysWithPassword(ctx, b.cfg.Password, "")
		if err != nil {
			return fmt.Errorf("creating cross-signing keys: %w", err)
		}
		if err := b.st.SetSetting(ctx, settingRecoveryKey, key); err != nil {
			return err
		}
		if err := mach.SignOwnDevice(ctx, mach.OwnIdentity()); err != nil {
			return fmt.Errorf("signing own device: %w", err)
		}
		if err := mach.SignOwnMasterKey(ctx); err != nil {
			return fmt.Errorf("signing own master key: %w", err)
		}
		b.log.Info().Msg("Matrix bot: cross-signing set up; its recovery key is kept in the database")
		return nil
	}
	if recoveryKey == "" {
		return errors.New("the bot has cross-signing keys made elsewhere: set VIGILUM_MATRIX_RECOVERY_KEY to verify its device")
	}
	return mach.VerifyWithRecoveryKey(ctx, recoveryKey)
}

// onMember joins rooms the bot is invited to and greets once joined.
func (b *Bot) onMember(ctx context.Context, evt *event.Event) {
	if evt.GetStateKey() != b.UserID().String() {
		return
	}
	content := evt.Content.AsMember()
	switch content.Membership {
	case event.MembershipInvite:
		log := b.log.With().Stringer("room_id", evt.RoomID).Stringer("inviter", evt.Sender).Logger()
		b.greetMu.Lock()
		b.toGreet[evt.RoomID] = true
		b.greetMu.Unlock()
		if _, err := b.cli.JoinRoomByID(ctx, evt.RoomID); err != nil {
			log.Warn().Err(err).Msg("Joining a room failed")
			return
		}
		log.Info().Msg("Joined a room on invite")
	case event.MembershipJoin:
		b.greetMu.Lock()
		greet := b.toGreet[evt.RoomID]
		delete(b.toGreet, evt.RoomID)
		b.greetMu.Unlock()
		if greet {
			b.notice(ctx, evt.RoomID, welcomeText)
		}
	case event.MembershipLeave, event.MembershipBan:
		b.forgetRoom(ctx, evt.RoomID)
	}
}

func (b *Bot) onMessage(ctx context.Context, evt *event.Event) {
	if evt.Sender == b.UserID() || tooOld(evt) {
		return
	}
	if content, ok := evt.Content.Parsed.(*event.MessageEventContent); ok {
		withArguments(content)
	}
	b.proc.Process(ctx, evt)
}

// notice sends a Markdown notice, with its plain-text body as fallback.
func (b *Bot) notice(ctx context.Context, roomID id.RoomID, markdown string) {
	content := formatNotice(markdown)
	if _, err := b.cli.SendMessageEvent(ctx, roomID, event.EventMessage, content); err != nil {
		b.log.Warn().Err(err).Stringer("room_id", roomID).Msg("Sending a Matrix message failed")
	}
}

// tooOld reports events from before the bot came back (or long delayed).
func tooOld(evt *event.Event) bool {
	return time.Since(time.UnixMilli(evt.Timestamp)) > maxCommandAge
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
