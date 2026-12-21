package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"gotgcalls/bridge"
	"gotgcalls/third_party/ubot"

	"github.com/Laky-64/gologging"
	tg "github.com/amarnathcjd/gogram/telegram"
	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"gotgcalls/third_party/ntgcalls"
)

func main() {
	// Reduce verbose WebRTC logging; keep ntgcalls at info to see connection details
	gologging.SetLevel(gologging.WarnLevel)
	gologging.GetLogger("ntgcalls").SetLevel(gologging.InfoLevel)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	configPath := "config.yaml"
	if len(os.Args) > 1 {
		configPath = os.Args[1]
	}

	cfg, err := bridge.LoadConfig(configPath)
	if err != nil {
		slog.Error("config error", "error", err)
		os.Exit(1)
	}

	media.RTPPortStart, media.RTPPortEnd = cfg.RTPStart, cfg.RTPEnd
	if len(os.Args) > 2 && os.Args[2] == "--check" {
		p, e := ntgcalls.GetProtocol()
		if e != nil {
			slog.Error("NTgCalls", "error", e)
			os.Exit(1)
		}
		slog.Info("configuration valid", "native", ntgcalls.Version(), "versions", p.Versions, "codecs", bridge.SIPCodecs(cfg))
		return
	}
	tgClient, err := tg.NewClient(tg.ClientConfig{
		AppID: cfg.TGAppID, Session: cfg.TGSession,
		AppHash: cfg.TGAppHash,
	})
	if err != nil {
		slog.Error("telegram client init failed", "error", err)
		os.Exit(1)
	}
	if err := tgClient.Start(); err != nil {
		slog.Error("telegram client start failed", "error", err)
		os.Exit(1)
	}

	if me, err := tgClient.GetMe(); err == nil && me != nil {
		logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
		logger.Info("telegram signed in", "self_id", me.ID)
	} else if err != nil {
		slog.Warn("telegram getMe failed", "error", err)
	}

	// Calls and notices need the owner's access hash, and the peer cache starts empty after a
	// restart: every call then failed with "no peer ... missing from cache" until the owner
	// wrote again. Recent dialogs carry it, since the owner has messaged this account.
	if _, err := tgClient.GetInputPeer(cfg.TGUserID); err != nil {
		if _, err := tgClient.GetDialogs(&tg.DialogOptions{Limit: 100}); err != nil {
			slog.Warn("loading dialogs failed", "error", err)
		}
		if _, err := tgClient.GetInputPeer(cfg.TGUserID); err != nil {
			slog.Warn("owner not in recent dialogs: send the gateway a message from the owner account", "user_id", cfg.TGUserID)
		}
	}

	if err := resolveAliases(tgClient, &cfg); err != nil {
		slog.Error("Telegram route resolution failed", "error", err)
		os.Exit(1)
	}
	tgBridge := ubot.NewInstance(tgClient)

	ua, err := sipgo.NewUA()
	if err != nil {
		slog.Error("sip ua init failed", "error", err)
		os.Exit(1)
	}

	defer ua.Close()
	transport := diago.Transport{Transport: cfg.SIPTransport, BindHost: cfg.BindHost, BindPort: cfg.SIPBindPort, ExternalHost: cfg.SIPExternalIP}
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	sipBridge := diago.NewDiago(ua,
		diago.WithTransport(transport), diago.WithLogger(logger),
		diago.WithMediaConfig(diago.MediaConfig{
			Codecs: bridge.SIPCodecs(cfg),
		}),
	)

	var bot *tg.Client
	var panel func(string, string)
	if token := os.Getenv("BRIDGE_BOT_TOKEN"); token != "" {
		bot, err = tg.NewClient(tg.ClientConfig{AppID: cfg.TGAppID, AppHash: cfg.TGAppHash, MemorySession: true, SessionName: "control"})
		if err != nil || bot.LoginBot(token) != nil {
			slog.Error("control bot login failed")
			os.Exit(1)
		}
		defer bot.Stop()
		panel = func(id, text string) {
			_, err := bot.SendMessage(cfg.TGUserID, text, &tg.SendOptions{ReplyMarkup: keypad(id)})
			if err != nil {
				logger.Warn("keypad unavailable, start the bot first")
			}
		}
	}
	// The vCard export and the names the owner assigns live on the data volume, never in git.
	contacts := bridge.LoadContacts("contacts.vcf", "contacts.json")
	// The gateway's own name is kept on the data volume, so a restart mid-call cannot mistake
	// a caller's name for it.
	idle := gatewayName(tgClient)
	callerID := func(first, last string) {
		if first == "" {
			first, last = idle[0], idle[1]
		}
		if _, err := tgClient.AccountUpdateProfile(clip(first), clip(last), ""); err != nil {
			logger.Warn("renaming gateway failed", "error", err)
		}
	}
	callerID("", "")
	service := bridge.NewService(cfg, sipBridge, tgBridge, logger,
		bridge.WithContacts(contacts),
		bridge.WithCallerID(callerID),
		bridge.WithPanel(panel), bridge.WithNotify(func(chatID int64, text string) {
			if _, err := tgClient.SendMessage(chatID, text); err != nil {
				logger.Warn("tg notify failed", "chat_id", chatID, "error", err)
			}
		}),
	)

	commands := func(m *tg.NewMessage) error {
		if !m.IsPrivate() || m.SenderID() != cfg.TGUserID {
			return nil
		}
		if reply := service.Command(ctx, m.SenderID(), m.Text()); reply != "" {
			_, err := m.Reply(reply)
			return err
		}
		return nil
	}
	tgClient.On("message:^/", commands)
	// Replying to a call notice with a name saves it for that number; a like confirms.
	tgClient.On("message", func(m *tg.NewMessage) error {
		// In a private chat gogram's SenderID is the chat, so authorship comes from Out.
		if !m.IsPrivate() || m.Message.Out || m.ChatID() != cfg.TGUserID || !m.IsReply() || strings.HasPrefix(m.Text(), "/") {
			return nil
		}
		orig, err := m.GetReplyMessage()
		if err != nil || !orig.Message.Out {
			logger.Info("reply ignored: not to a gateway notice", "error", err)
			return nil
		}
		number, err := contacts.Remember(orig.Text(), m.Text())
		if err != nil {
			logger.Warn("saving contact failed", "error", err)
			return nil
		}
		if number != "" {
			logger.Info("contact saved from reply", "number", number)
			if err := m.React("👍"); err != nil {
				logger.Warn("reaction failed", "error", err)
			}
		}
		return nil
	})
	if bot != nil {
		bot.On("message:^/", commands)
		bot.AddCallbackHandler(string(tg.OnCallbackQuery), func(q *tg.CallbackQuery) error {
			if !q.IsPrivate() || q.GetSenderID() != cfg.TGUserID {
				return nil
			}
			_, err := q.Answer(service.Button(ctx, q.GetSenderID(), q.DataString()))
			return err
		})
	}
	var wg sync.WaitGroup
	for _, line := range service.Lines() {
		wg.Go(func() { service.Register(ctx, line) })
	}
	err = service.Start(ctx)
	unexpected := ctx.Err() == nil
	cancel()
	wg.Wait()
	service.Wait()
	tgBridge.Close()
	tgClient.Stop()

	if err != nil && unexpected {
		slog.Error("bridge stopped with error", "error", err)
		os.Exit(1)
	}
	logger.Info("shutdown complete")
}

func gatewayName(c *tg.Client) [2]string {
	var n [2]string
	if b, err := os.ReadFile("gateway-name.json"); err == nil && json.Unmarshal(b, &n) == nil && n[0] != "" {
		return n
	}
	if me, err := c.GetMe(); err == nil && me != nil {
		n = [2]string{me.FirstName, me.LastName}
		b, _ := json.Marshal(n)
		_ = os.WriteFile("gateway-name.json", b, 0o600)
	}
	return n
}

// clip keeps a name within Telegram's 64-character limit.
func clip(s string) string {
	if r := []rune(s); len(r) > 64 {
		return string(r[:64])
	}
	return s
}
