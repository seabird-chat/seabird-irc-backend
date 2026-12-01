package seabird_irc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"
	"gopkg.in/irc.v4"

	"github.com/seabird-chat/seabird-go"
	"github.com/seabird-chat/seabird-go/pb"

	"github.com/seabird-chat/seabird-irc-backend/internal/ircx"
	"github.com/seabird-chat/seabird-irc-backend/internal/ircx/sasl"
)

const connectTimeout = 15 * time.Second

type IRCConfig struct {
	IRCHost           string
	IRCID             string
	Nick              string
	User              string
	Name              string
	Pass              string
	Debug             bool
	CommandPrefix     string
	Channels          []string
	NickCheckDuration time.Duration

	// SASLPass enables SASL PLAIN as SASLUser. Otherwise, with a client
	// certificate from the TLSCert and TLSKey files, SASL EXTERNAL is
	// used.
	SASLUser string
	SASLPass string
	TLSCert  string
	TLSKey   string

	Logger zerolog.Logger

	SeabirdHost  string
	SeabirdToken string
}

type Backend struct {
	id                string
	channels          []string
	cmdPrefix         string
	targetNick        string
	lastNickCheck     time.Time
	nickCheckDuration time.Duration
	logger            zerolog.Logger
	irc               *ircx.Client
	inner             *seabird.ChatIngestClient
	outputStream      chan *pb.ChatEvent
}

func New(config IRCConfig) (*Backend, error) {
	client, err := seabird.NewChatIngestClient(config.SeabirdHost, config.SeabirdToken)
	if err != nil {
		return nil, fmt.Errorf("failed to create new chat ingest client: %w", err)
	}

	b := &Backend{
		id:                config.IRCID,
		channels:          config.Channels,
		logger:            config.Logger,
		cmdPrefix:         config.CommandPrefix,
		targetNick:        config.Nick,
		lastNickCheck:     time.Now(),
		nickCheckDuration: config.NickCheckDuration,
		inner:             client,
		outputStream:      make(chan *pb.ChatEvent, 10),
	}

	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()

	var dialer ircx.Dialer
	var mech sasl.Client

	switch {
	case config.SASLPass != "":
		mech = sasl.NewPlainClient("", config.SASLUser, config.SASLPass)
	case config.TLSCert != "":
		mech = sasl.NewExternalClient("")
	}

	if config.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(config.TLSCert, config.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("failed to load client certificate: %w", err)
		}

		dialer.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}

	nc, err := dialer.Dial(ctx, config.IRCHost)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to irc: %w", err)
	}

	ircConfig := ircx.Config{
		Nick:    config.Nick,
		User:    config.User,
		Name:    config.Name,
		Pass:    config.Pass,
		SASL:    mech,
		Handler: ircx.HandlerFunc(b.ircHandler),
		TraceRead: func(m *irc.Message, err error) {
			var pe *ircx.ParseError
			switch {
			case errors.As(err, &pe):
				b.logger.Warn().Err(err).Msg("failed to parse irc message")
			case err == nil && config.Debug:
				b.logger.Debug().Msgf("<-- %s", m)
			}
		},
	}

	if config.Debug {
		ircConfig.TraceWrite = func(m *irc.Message, err error) {
			b.logger.Debug().Err(err).Msgf("--> %s", m)
		}
	}

	b.irc = ircx.NewClient(nc, ircConfig)

	return b, nil
}

func (b *Backend) ircHandler(ctx context.Context, c *ircx.Client, msg *irc.Message) {
	switch msg.Command {
	case "001":
		for _, channel := range b.channels {
			_ = b.writeIRCMessage(ctx, &irc.Message{
				Command: "JOIN",
				Params:  []string{channel},
			}, nil)
		}
	case "PRIVMSG":
		b.handlePrivmsg(msg)
	case "JOIN":
		if msg.Prefix.Name == b.irc.CurrentNick() {
			b.writeEvent(&pb.ChatEvent{Inner: &pb.ChatEvent_JoinChannel{JoinChannel: &pb.JoinChannelChatEvent{
				ChannelId:   msg.Params[0],
				DisplayName: msg.Params[0],
			}}})
		}
	case "PART":
		if msg.Prefix.Name == b.irc.CurrentNick() {
			b.writeEvent(&pb.ChatEvent{Inner: &pb.ChatEvent_LeaveChannel{LeaveChannel: &pb.LeaveChannelChatEvent{
				ChannelId: msg.Params[0],
			}}})
		}
	case "KICK":
		if msg.Params[1] == b.irc.CurrentNick() {
			b.writeEvent(&pb.ChatEvent{Inner: &pb.ChatEvent_LeaveChannel{LeaveChannel: &pb.LeaveChannelChatEvent{
				ChannelId: msg.Params[0],
			}}})
		}
	case "QUIT":
		if msg.Prefix.User == b.targetNick {
			b.checkCurrentNick(ctx)
		}
	case irc.RPL_TOPIC:
		b.writeEvent(&pb.ChatEvent{Inner: &pb.ChatEvent_ChangeChannel{ChangeChannel: &pb.ChangeChannelChatEvent{
			ChannelId:   msg.Params[1],
			DisplayName: msg.Params[1],
			Topic:       msg.Trailing(),
		}}})
	default:
	}

	if time.Since(b.lastNickCheck) > b.nickCheckDuration {
		b.checkCurrentNick(ctx)
	}
}

func (b *Backend) checkCurrentNick(ctx context.Context) {
	currentNick := b.irc.CurrentNick()
	if currentNick != b.targetNick {
		b.logger.Warn().
			Str("target_nick", b.targetNick).
			Str("current_nick", currentNick).
			Msg("Current nick doesn't match target nick, trying to change NICK")
		_ = b.writeIRCMessage(ctx, &irc.Message{
			Command: "NICK",
			Params:  []string{b.targetNick},
		}, nil)
	}

	b.lastNickCheck = time.Now()
}

// writeSuccess reports that the request with the given ID worked, with the
// IDs the server gave the message it sent, if any.
func (b *Backend) writeSuccess(id string, messageIDs ...string) {
	b.writeEvent(&pb.ChatEvent{
		Id:    id,
		Inner: &pb.ChatEvent_Success{Success: &pb.SuccessChatEvent{MessageIds: messageIDs}},
	})
}

func (b *Backend) writeFailure(id, reason string) {
	b.writeEvent(&pb.ChatEvent{
		Id:    id,
		Inner: &pb.ChatEvent_Failed{Failed: &pb.FailedChatEvent{Reason: reason}},
	})
}

// confirm reports whether req worked. For a message, receipt says how the
// server answered; for anything else it waits for the server to process
// req, then judges by the state the server left us in.
func (b *Backend) confirm(ctx context.Context, req *pb.ChatRequest, receipt *ircx.Receipt) {
	id := req.Id

	if receipt != nil {
		// Without labeled responses, all we know is that the server
		// processed the message, so that's reported as success.
		ids, err := receipt.Wait(ctx)

		// A message the server never answered for was probably delivered,
		// and failing it would invite a retry that sends it twice. The
		// IDs are left out since a part may be missing from them.
		if errors.Is(err, ircx.ErrNoResponse) {
			b.logger.Warn().Err(err).Str("id", id).Msg("no response to message send, assuming it was delivered")
			b.writeSuccess(id)
			return
		}

		if err != nil {
			b.logger.Warn().Err(err).Str("id", id).Msg("message send failed")
			b.writeFailure(id, err.Error())
			return
		}

		b.writeSuccess(id, ids...)
		return
	}

	if err := b.irc.Sync(ctx); err != nil {
		b.logger.Warn().Err(err).Str("id", id).Msg("failed to confirm request")
		b.writeFailure(id, err.Error())
		return
	}

	switch v := req.Inner.(type) {
	case *pb.ChatRequest_JoinChannel:
		if _, ok := b.irc.Channel(v.JoinChannel.ChannelName); ok {
			b.writeSuccess(id)
		} else {
			b.writeFailure(id, "channel not joined")
		}
	case *pb.ChatRequest_LeaveChannel:
		if _, ok := b.irc.Channel(v.LeaveChannel.ChannelId); !ok {
			b.writeSuccess(id)
		} else {
			b.writeFailure(id, "channel not left")
		}
	case *pb.ChatRequest_UpdateChannelInfo:
		info, ok := b.irc.Channel(v.UpdateChannelInfo.ChannelId)
		if ok && info.Topic == v.UpdateChannelInfo.Topic {
			b.writeSuccess(id)
		} else {
			b.writeFailure(id, "topic not changed")
		}
	default:
		b.logger.Warn().Msgf("unknown request type to confirm: %T", req)
	}
}

func (b *Backend) handlePrivmsg(msg *irc.Message) {
	if event := eventFromPrivmsg(msg, b.irc.CurrentNick(), b.cmdPrefix); event != nil {
		b.writeEvent(event)
	}
}

func (b *Backend) writeEvent(e *pb.ChatEvent) {
	// Note that we need to allow events to be dropped so we don't lose the
	// connection when the gRPC service is down.
	select {
	case b.outputStream <- e:
	default:
	}
}

func (b *Backend) handleIngest(ctx context.Context) {
	ingestStream, err := b.inner.IngestEventsWithHello(&pb.HelloChatEvent{
		BackendInfo: &pb.HelloChatEvent_Backend{Type: "irc", Id: b.id, DisplayName: "IRC"},

		// The hello goes out before caps are negotiated, so replies are
		// always advertised and ignored when message-tags isn't enabled.
		Features: []pb.BackendFeature{pb.BackendFeature_BACKEND_FEATURE_REPLY},
	})
	if err != nil {
		b.logger.Warn().Err(err).Msg("got error while calling ingest events")
		return
	}

	// Send any events we need in order to update the state of core.
	for _, channel := range b.irc.Channels() {
		err = ingestStream.Send(&pb.ChatEvent{
			Inner: &pb.ChatEvent_JoinChannel{
				JoinChannel: &pb.JoinChannelChatEvent{
					ChannelId:   channel.Name,
					DisplayName: channel.Name,
					Topic:       channel.Topic,
				},
			},
		})
		if err != nil {
			break
		}
	}

	if err != nil {
		b.logger.Warn().Err(err).Msg("got error while sending initial state")
		return
	}

	// Loop through all events and handle them
	for {
		select {
		case event := <-b.outputStream:
			b.logger.Debug().Msgf("Sending event: %+v", event)

			err := ingestStream.Send(event)
			if err != nil {
				b.logger.Warn().Err(err).Msgf("got error while sending event: %+v", event)
				return
			}
		case msg, ok := <-ingestStream.C:
			if !ok {
				b.logger.Warn().Err(errors.New("ingest stream ended")).Msg("unexpected end of ingest stream")
				return
			}

			switch v := msg.Inner.(type) {
			// Actions are sent a line at a time, so they're always wrapped.
			case *pb.ChatRequest_PerformAction:
				err = b.writeText(ctx, b.irc.SendAction, v.PerformAction.ChannelId,
					strings.Join(renderLines(v.PerformAction.Text, v.PerformAction.RootBlock), "\n"),
					v.PerformAction.ReplyTo, msg)
			case *pb.ChatRequest_PerformPrivateAction:
				err = b.writeText(ctx, b.irc.SendAction, v.PerformPrivateAction.UserId,
					strings.Join(renderLines(v.PerformPrivateAction.Text, v.PerformPrivateAction.RootBlock), "\n"),
					v.PerformPrivateAction.ReplyTo, msg)
			case *pb.ChatRequest_SendMessage:
				err = b.writeText(ctx, b.irc.SendPrivmsg, v.SendMessage.ChannelId,
					b.renderText(v.SendMessage.Text, v.SendMessage.RootBlock), v.SendMessage.ReplyTo, msg)
			case *pb.ChatRequest_SendPrivateMessage:
				err = b.writeText(ctx, b.irc.SendPrivmsg, v.SendPrivateMessage.UserId,
					b.renderText(v.SendPrivateMessage.Text, v.SendPrivateMessage.RootBlock), v.SendPrivateMessage.ReplyTo, msg)
			case *pb.ChatRequest_JoinChannel:
				err = b.writeIRCMessage(ctx, &irc.Message{
					Command: "JOIN",
					Params:  []string{v.JoinChannel.ChannelName},
				}, msg)
			case *pb.ChatRequest_LeaveChannel:
				err = b.writeIRCMessage(ctx, &irc.Message{
					Command: "PART",
					Params:  []string{v.LeaveChannel.ChannelId},
				}, msg)
			case *pb.ChatRequest_UpdateChannelInfo:
				err = b.writeIRCMessage(ctx, &irc.Message{
					Command: "TOPIC",
					Params:  []string{v.UpdateChannelInfo.ChannelId, v.UpdateChannelInfo.Topic},
				}, msg)
			case *pb.ChatRequest_Metadata:
				config := make(map[string]string)
				config["command_prefix"] = b.cmdPrefix

				b.writeEvent(&pb.ChatEvent{
					Id: msg.Id,
					Inner: &pb.ChatEvent_Metadata{
						Metadata: &pb.MetadataChatEvent{
							Values: config,
						}},
				})
			default:
				b.logger.Warn().Msgf("unknown msg type: %T", msg.Inner)
			}

			if err != nil {
				b.logger.Warn().Err(err).Msg("failed to write irc message")
				return
			}

		case <-ctx.Done():
			return
		}
	}
}

func (b *Backend) runGrpc(ctx context.Context) error {
	for {
		b.handleIngest(ctx)

		// If the context exited, we're shutting down
		err := ctx.Err()
		if err != nil {
			return err
		}

		time.Sleep(5 * time.Second)
	}
}

func (b *Backend) Run() error {
	errGroup, ctx := errgroup.WithContext(context.Background())

	errGroup.Go(func() error { return b.runGrpc(ctx) })
	errGroup.Go(func() error { return b.irc.Run(ctx) })

	return errGroup.Wait()
}
