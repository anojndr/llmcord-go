package app

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestShouldIgnoreIncomingMessageIgnoresAtAIPhraseWithoutBotMention(t *testing.T) {
	t.Parallel()

	message := new(discordgo.Message)
	message.Author = newDiscordUser("user-1", false)
	message.GuildID = "guild-1"
	message.Content = "hi at ai"

	if !shouldIgnoreIncomingMessage(message, "bot-user") {
		t.Fatal("expected at ai phrase to be ignored without direct bot mention")
	}
}

func TestShouldIgnoreIncomingMessageAcceptsDirectBotMention(t *testing.T) {
	t.Parallel()

	message := new(discordgo.Message)
	message.Author = newDiscordUser("user-1", false)
	message.GuildID = "guild-1"
	message.Content = "<@bot-user> hi"

	if shouldIgnoreIncomingMessage(message, "bot-user") {
		t.Fatal("expected direct bot mention to be accepted")
	}
}

func TestMessageMentionsBotRequiresDirectMention(t *testing.T) {
	t.Parallel()

	ignoredCases := []string{
		"at ai hi",
		"hi at ai",
		"please look at ai benchmarks",
	}

	for _, content := range ignoredCases {
		message := new(discordgo.Message)
		message.Content = content

		if messageMentionsBot(message, "bot-user") {
			t.Fatalf("expected message to not mention bot: %q", content)
		}
	}

	acceptedCases := []string{
		"<@bot-user> hi",
		"hi <@bot-user>",
		"<@!bot-user> hi",
	}

	for _, content := range acceptedCases {
		message := new(discordgo.Message)
		message.Content = content

		if !messageMentionsBot(message, "bot-user") {
			t.Fatalf("expected message to mention bot: %q", content)
		}
	}
}

func TestTrimBotMentionRemovesBotMentions(t *testing.T) {
	t.Parallel()

	testCases := map[string]string{
		"<@bot-user>: explain this image":     "explain this image",
		"hi <@bot-user>":                      "hi",
		"<@!bot-user> explain this image":     "explain this image",
		"<@bot-user> hi <@bot-user>":          "hi",
		"hello, <@bot-user> please summarize": "hello, please summarize",
		"<@bot-user> at ai test":              "at ai test",
	}

	for input, want := range testCases {
		trimmed := trimBotMention(input, "bot-user")
		if trimmed != want {
			t.Fatalf("unexpected trimmed text for %q: got %q want %q", input, trimmed, want)
		}
	}
}

func TestTrimBotMentionLeavesMessagesWithoutMentionsUnchanged(t *testing.T) {
	t.Parallel()

	const original = "  please explain this image  "

	trimmed := trimBotMention(original, "bot-user")
	if trimmed != original {
		t.Fatalf("unexpected trimmed text: got %q want %q", trimmed, original)
	}
}

func TestResolveParentMessageDoesNotChainMessagesContainingBotMention(t *testing.T) {
	t.Parallel()

	const testMentionChannelID = "channel-1"

	session, err := discordgo.New("Bot discord-token")
	if err != nil {
		t.Fatalf("create discord session: %v", err)
	}

	session.State.User = newDiscordUser("bot-user", true)

	guild := new(discordgo.Guild)
	guild.ID = "guild-1"

	err = session.State.GuildAdd(guild)
	if err != nil {
		t.Fatalf("add guild to state: %v", err)
	}

	channel := new(discordgo.Channel)
	channel.ID = testMentionChannelID
	channel.GuildID = guild.ID
	channel.Type = discordgo.ChannelTypeGuildText

	err = session.State.ChannelAdd(channel)
	if err != nil {
		t.Fatalf("add channel to state: %v", err)
	}

	client := new(http.Client)
	client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request: %s %s", request.Method, request.URL.Path)

		return nil, errUnexpectedTestRequest
	})
	session.Client = client

	instance := new(bot)
	instance.session = session

	message := new(discordgo.Message)
	message.ID = "message-1"
	message.ChannelID = channel.ID
	message.GuildID = guild.ID
	message.Author = newDiscordUser("user-1", false)
	message.Content = "<@bot-user> continue"

	parent, failed := instance.resolveParentMessage(message, "bot-user")
	if failed {
		t.Fatal("expected resolveParentMessage to succeed")
	}

	if parent != nil {
		t.Fatalf("expected no implicit parent message, got %#v", parent)
	}
}

func TestHandleMessageCreateDropsNilAuthorWithoutPanic(t *testing.T) {
	t.Parallel()

	session, err := discordgo.New("Bot discord-token")
	if err != nil {
		t.Fatalf("create discord session: %v", err)
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	configText := []byte("bot_token: discord-token\n" +
		"providers:\n" +
		"  openai:\n" +
		"    base_url: https://api.example.com/v1\n" +
		"    api_key: test-key\n" +
		"models:\n" +
		"  openai/gpt-test:\n")

	if err := os.WriteFile(configPath, configText, 0o600); err != nil {
		t.Fatalf("write test config: %v", err)
	}

	instance := new(bot)
	instance.session = session
	instance.configPath = configPath
	instance.nodes = newMessageNodeStore(10)

	message := new(discordgo.Message)
	message.ID = "nil-author-message"
	message.ChannelID = "channel-1"

	instance.handleMessageCreate(nil, &discordgo.MessageCreate{Message: message})
}

func TestPreviousMessageCanChainRejectsNilAuthor(t *testing.T) {
	t.Parallel()

	message := new(discordgo.Message)
	previous := new(discordgo.Message)
	previous.Author = newDiscordUser("user-1", false)

	if previousMessageCanChain(message, previous, "bot-user") {
		t.Fatal("expected nil author to reject chaining")
	}
}
