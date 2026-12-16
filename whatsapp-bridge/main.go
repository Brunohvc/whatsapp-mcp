package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"math"
	"math/rand"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"
	"github.com/skip2/go-qrcode"

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	db, err := sql.Open("sqlite3", "file:store/messages.db?_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			direct_path TEXT,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	// Databases created before the direct_path column
	if _, err := db.Exec("ALTER TABLE messages ADD COLUMN direct_path TEXT"); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		db.Close()
		return nil, fmt.Errorf("failed to add direct_path column: %v", err)
	}

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, direct_path, media_key, file_sha256, file_enc_sha256, file_length)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// Media captions: promo groups post each deal as a photo with the link in the caption
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	} else if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetCaption()
	} else if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}
	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	ID      string `json:"id,omitempty"` // id of the sent message (to pin it)
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
	// LinkPreview, with no MediaPath, sends the message as text with a link card (see buildLinkPreview)
	LinkPreview *LinkPreview `json:"link_preview,omitempty"`
	// Mentions are JIDs (e.g. "123@lid") tagged in the message; the text must carry "@<user>" for each one
	Mentions []string `json:"mentions,omitempty"`
}

// LinkPreview is the card under a text message; tapping it opens URL. WhatsApp's own apps build it on the sender's
// side, so without this the bridge sends a bare link. The image is ours (the product photo), uploaded as a high-quality
// link thumbnail so the card is the large one, and ThumbPath is the small inline JPEG shown while it loads. The pechinchao
// groups switched from photo-with-caption to this card on 20/11/2026 to test whether a tappable image sells more.
type LinkPreview struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	ImagePath   string `json:"image_path,omitempty"`
	ThumbPath   string `json:"thumb_path,omitempty"`
}

// linkPreviewErr prefixes every error raised before anything is sent, so the caller knows it is safe to retry another way
const linkPreviewErr = "link preview: "

func buildLinkPreview(ctx context.Context, client *whatsmeow.Client, message string, p *LinkPreview) (*waProto.ExtendedTextMessage, error) {
	if p.URL == "" || !strings.Contains(message, p.URL) {
		return nil, fmt.Errorf("the url %q is not in the message", p.URL)
	}
	ext := &waProto.ExtendedTextMessage{
		Text:        proto.String(message),
		MatchedText: proto.String(p.URL),
		Title:       proto.String(p.Title),
		PreviewType: waProto.ExtendedTextMessage_NONE.Enum(),
	}
	if p.Description != "" {
		ext.Description = proto.String(p.Description)
	}
	if p.ThumbPath != "" {
		thumb, err := os.ReadFile(p.ThumbPath)
		if err != nil {
			return nil, fmt.Errorf("reading thumbnail: %w", err)
		}
		ext.JPEGThumbnail = thumb
	}
	if p.ImagePath != "" {
		data, err := os.ReadFile(p.ImagePath)
		if err != nil {
			return nil, fmt.Errorf("reading image: %w", err)
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("reading image size: %w", err)
		}
		resp, err := client.Upload(ctx, data, whatsmeow.MediaLinkThumbnail)
		if err != nil {
			return nil, fmt.Errorf("uploading image: %w", err)
		}
		ext.ThumbnailDirectPath = proto.String(resp.DirectPath)
		ext.ThumbnailSHA256 = resp.FileSHA256
		ext.ThumbnailEncSHA256 = resp.FileEncSHA256
		ext.MediaKey = resp.MediaKey
		ext.MediaKeyTimestamp = proto.Int64(time.Now().Unix())
		ext.ThumbnailWidth = proto.Uint32(uint32(cfg.Width))
		ext.ThumbnailHeight = proto.Uint32(uint32(cfg.Height))
	}
	return ext, nil
}

// Function to send a WhatsApp message
// newMediaHTTPClient is the client for media uploads and downloads. whatsmeow's default has no timeout, and on
// 24–25/10/2026 one dead HTTP/2 connection to the media server held every upload (and the send behind it) for
// 13 hours. The timeout fails the request; the HTTP/2 pings drop the dead connection so the next one gets a new one.
func newMediaHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}
	return &http.Client{Transport: transport, Timeout: timeout}
}

// sendTimeout bounds one /api/send (media upload + send). Without it, on 25/10/2026 a websocket write stuck after a
// reconnect held two group sends for 90 minutes; they went out late, after the caller had given up and logged nothing.
// It stays under the 120 s the pechinchao script waits, so the caller always gets a clear answer.
const sendTimeout = 100 * time.Second

func sendWhatsAppMessage(client *whatsmeow.Client, recipient string, message string, mediaPath string, preview *LinkPreview, mentions []string) (bool, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	type sendResult struct {
		ok     bool
		result string
		id     string
	}
	done := make(chan sendResult, 1)
	go func() {
		ok, result, id := sendWithContext(ctx, client, recipient, message, mediaPath, preview, mentions)
		done <- sendResult{ok, result, id}
	}()
	select {
	case r := <-done:
		if !r.ok && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The connection is alive for reads but not for writes: drop it so whatsmeow reconnects and the next send works
			go client.ResetConnection()
			r.result += " (timed out; connection reset)"
		}
		return r.ok, r.result, r.id
	case <-ctx.Done():
		// On 28/10/2026 the media_conn query got stuck writing to the websocket, which ignores ctx, while holding
		// whatsmeow's mediaConnLock: this send never returned and every upload after it waited on the lock for hours.
		// Answer the caller now and drop the connection, which fails the stuck write and frees the lock. The send
		// goroutine then sees the expired ctx, so it cannot go out late.
		go client.ResetConnection()
		return false, fmt.Sprintf("send stuck for %s; connection reset", sendTimeout), ""
	}
}

func sendWithContext(ctx context.Context, client *whatsmeow.Client, recipient string, message string, mediaPath string, preview *LinkPreview, mentions []string) (bool, string, string) {
	var mentionCtx *waProto.ContextInfo
	if len(mentions) > 0 {
		mentionCtx = &waProto.ContextInfo{MentionedJID: mentions}
	}
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", ""
	}

	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err), ""
		}
	} else {
		// Create JID from phone number
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	msg := &waProto.Message{}

	if preview != nil && mediaPath == "" {
		ext, err := buildLinkPreview(ctx, client, message, preview)
		if err != nil {
			return false, linkPreviewErr + err.Error(), ""
		}
		ext.ContextInfo = mentionCtx
		msg.ExtendedTextMessage = ext
	} else if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err), ""
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			// Sem o tipo certo o WhatsApp não abre o PDF como PDF
			mimeType = mime.TypeByExtension("." + fileExt)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(ctx, mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err), ""
		}

		fmt.Println("Media uploaded", resp)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				ContextInfo:   mentionCtx,
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err), ""
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			fileName := filepath.Base(mediaPath)
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title: proto.String(fileName),
				// O app mostra FileName; sem ele o documento chega como "Sem título"
				FileName:      proto.String(fileName),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else if mentionCtx != nil {
		msg.ExtendedTextMessage = &waProto.ExtendedTextMessage{Text: proto.String(message), ContextInfo: mentionCtx}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Send message
	resp, err := client.SendMessage(ctx, recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err), ""
	}

	if msg.ExtendedTextMessage != nil {
		// the caller checks this wording to know the card went, not a bare link
		return true, fmt.Sprintf("Message with link preview sent to %s", recipient), resp.ID
	}
	return true, fmt.Sprintf("Message sent to %s", recipient), resp.ID
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, directPath string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", "", nil, nil, nil, 0
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetDirectPath(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetDirectPath(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetDirectPath(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			doc.GetURL(), doc.GetDirectPath(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", "", nil, nil, nil, 0
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	sender := msg.Info.Sender.User

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		directPath,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Log based on message type
		if mediaType != "" {
			fmt.Printf("[%s] %s %s: [%s: %s] %s\n", timestamp, direction, sender, mediaType, filename, content)
		} else if content != "" {
			fmt.Printf("[%s] %s %s: %s\n", timestamp, direction, sender, content)
		}
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url, directPath string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, COALESCE(direct_path, ''), media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &directPath, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url, directPath string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := fmt.Sprintf("store/%s", strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// Generate a local path for the file
	localPath = fmt.Sprintf("%s/%s", chatDir, filename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if (url == "" && directPath == "") || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

	// Messages stored before the direct_path column only have the URL
	if directPath == "" {
		directPath = extractDirectPathFromURL(url)
	}

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client
	mediaData, err := client.Download(context.Background(), downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	// Keep the query: oh, oe and _nc_sid are the CDN signature, and without them the download gets a 403.
	// whatsmeow appends "&hash=..." straight to the direct path, so it must carry the "?".
	return "/" + parts[1]
}

// Start a REST API server to expose the WhatsApp client functionality
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int) {
	// Handler for sending messages
	http.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		fmt.Println("Received request to send message", req.Message, req.MediaPath)

		// Send the message
		success, message, sentID := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath, req.LinkPreview, req.Mentions)
		fmt.Println("Message sent", success, message)
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
			ID:      sentID,
		})
	})

	// Pin (or unpin) a message for everyone in a chat. duration_secs: 86400, 604800 or 2592000 (30 days, the default
	// and the longest WhatsApp allows). sender defaults to this account (pinning our own message).
	http.HandleFunc("/api/message/pin", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatJID      string `json:"chat_jid"`
			MessageID    string `json:"message_id"`
			Sender       string `json:"sender"`
			DurationSecs uint32 `json:"duration_secs"`
			Unpin        bool   `json:"unpin"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatJID == "" || req.MessageID == "" {
			http.Error(w, "chat_jid and message_id are required", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		falhou := func(m string) {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(SendMessageResponse{Success: false, Message: m})
		}
		chat, err := types.ParseJID(req.ChatJID)
		if err != nil {
			falhou(fmt.Sprintf("chat_jid: %v", err))
			return
		}
		if client.Store.ID == nil {
			falhou("Not connected to WhatsApp")
			return
		}
		sender := client.Store.ID.ToNonAD()
		if req.Sender != "" {
			if sender, err = types.ParseJID(req.Sender); err != nil {
				falhou(fmt.Sprintf("sender: %v", err))
				return
			}
		}
		pin := &waProto.PinInChatMessage{
			Key:               client.BuildMessageKey(chat, sender, req.MessageID),
			Type:              waProto.PinInChatMessage_PIN_FOR_ALL.Enum(),
			SenderTimestampMS: proto.Int64(time.Now().UnixMilli()),
		}
		msg := &waProto.Message{PinInChatMessage: pin}
		dur := req.DurationSecs
		if req.Unpin {
			pin.Type = waProto.PinInChatMessage_UNPIN_FOR_ALL.Enum()
		} else {
			if dur == 0 {
				dur = 30 * 24 * 3600
			}
			msg.MessageContextInfo = &waProto.MessageContextInfo{MessageAddOnDurationInSecs: proto.Uint32(dur)}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		resp, err := client.SendMessage(ctx, chat, msg)
		if err != nil {
			falhou(fmt.Sprintf("pin: %v", err))
			return
		}
		acao := fmt.Sprintf("pinned %s in %s for %d s", req.MessageID, chat, dur)
		if req.Unpin {
			acao = fmt.Sprintf("unpinned %s in %s", req.MessageID, chat)
		}
		fmt.Println(acao)
		json.NewEncoder(w).Encode(SendMessageResponse{Success: true, Message: acao, ID: resp.ID})
	})

	// Handler for checking numbers on WhatsApp (resolves the real JID, e.g. Brazilian numbers with or without the 9th digit)
	http.HandleFunc("/api/check", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Phones []string `json:"phones"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Phones) == 0 {
			http.Error(w, "Phones are required", http.StatusBadRequest)
			return
		}

		phones := make([]string, len(req.Phones))
		for i, phone := range req.Phones {
			if !strings.HasPrefix(phone, "+") {
				phone = "+" + phone
			}
			phones[i] = phone
		}

		resp, err := client.IsOnWhatsApp(context.Background(), phones)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to check numbers: %v", err), http.StatusInternalServerError)
			return
		}

		type checkResult struct {
			Query      string `json:"query"`
			OnWhatsApp bool   `json:"on_whatsapp"`
			JID        string `json:"jid"`
			PhoneJID   string `json:"phone_jid"`
		}
		results := make([]checkResult, 0, len(resp))
		for _, item := range resp {
			phoneJID := ""
			if !item.PhoneNumber.IsEmpty() {
				phoneJID = item.PhoneNumber.String()
			}
			results = append(results, checkResult{Query: item.Query, OnWhatsApp: item.IsIn, JID: item.JID.String(), PhoneJID: phoneJID})
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(results)
	})

	// Handler for creating a group (optionally private: join approval, admin-only add/edit/send)
	http.HandleFunc("/api/group/create", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Name          string   `json:"name"`
			Participants  []string `json:"participants"`
			Description   string   `json:"description"`
			JoinApproval  bool     `json:"join_approval"`
			AdminAddOnly  bool     `json:"admin_add_only"`
			AdminEditOnly bool     `json:"admin_edit_only"`
			AdminSendOnly bool     `json:"admin_send_only"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
			http.Error(w, "Name is required", http.StatusBadRequest)
			return
		}

		participants := make([]types.JID, 0, len(req.Participants))
		for _, p := range req.Participants {
			jid, err := types.ParseJID(p)
			if err != nil {
				http.Error(w, fmt.Sprintf("Invalid participant JID %s: %v", p, err), http.StatusBadRequest)
				return
			}
			participants = append(participants, jid)
		}

		createReq := whatsmeow.ReqCreateGroup{
			Name:                        req.Name,
			Participants:                participants,
			GroupLocked:                 types.GroupLocked{IsLocked: req.AdminEditOnly},
			GroupAnnounce:               types.GroupAnnounce{IsAnnounce: req.AdminSendOnly},
			GroupMembershipApprovalMode: types.GroupMembershipApprovalMode{IsJoinApprovalRequired: req.JoinApproval},
		}
		if req.AdminAddOnly {
			createReq.MemberAddMode = types.GroupMemberAddModeAdmin
		}

		ctx := context.Background()
		info, err := client.CreateGroup(ctx, createReq)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to create group: %v", err), http.StatusInternalServerError)
			return
		}

		// The group exists from here on, so later failures are reported but don't fail the request
		var warnings []string
		if req.Description != "" {
			if err := client.SetGroupDescription(ctx, info.JID, req.Description); err != nil {
				warnings = append(warnings, fmt.Sprintf("description: %v", err))
			}
		}
		inviteLink, err := client.GetGroupInviteLink(ctx, info.JID, false)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("invite link: %v", err))
		}
		current, err := client.GetGroupInfo(ctx, info.JID)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("group info: %v", err))
			current = info
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"jid":             current.JID.String(),
			"name":            current.Name,
			"invite_link":     inviteLink,
			"join_approval":   current.IsJoinApprovalRequired,
			"member_add_mode": current.MemberAddMode,
			"admin_edit_only": current.IsLocked,
			"admin_send_only": current.IsAnnounce,
			"participants":    len(current.Participants),
			"warnings":        warnings,
		})
	})

	// Handler for linking existing groups to a community; each group is reported on its own
	http.HandleFunc("/api/community/link", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Community string   `json:"community"`
			Groups    []string `json:"groups"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Community == "" || len(req.Groups) == 0 {
			http.Error(w, "Community and groups are required", http.StatusBadRequest)
			return
		}

		parent, err := types.ParseJID(req.Community)
		if err != nil || parent.Server != types.GroupServer {
			http.Error(w, "Community must be a group JID (@g.us)", http.StatusBadRequest)
			return
		}

		ctx := context.Background()
		results := make([]map[string]interface{}, 0, len(req.Groups))
		for _, g := range req.Groups {
			child, err := types.ParseJID(g)
			if err != nil || child.Server != types.GroupServer {
				results = append(results, map[string]interface{}{"group": g, "success": false, "error": "invalid group JID"})
				continue
			}
			if err := client.LinkGroup(ctx, parent, child); err != nil {
				results = append(results, map[string]interface{}{"group": g, "success": false, "error": err.Error()})
				continue
			}
			results = append(results, map[string]interface{}{"group": g, "success": true})
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(results)
	})

	// Handler that lists a community's groups, including its announcement group
	http.HandleFunc("/api/community/groups", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Community string `json:"community"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Community == "" {
			http.Error(w, "Community is required", http.StatusBadRequest)
			return
		}

		parent, err := types.ParseJID(req.Community)
		if err != nil || parent.Server != types.GroupServer {
			http.Error(w, "Community must be a group JID (@g.us)", http.StatusBadRequest)
			return
		}

		subs, err := client.GetSubGroups(context.Background(), parent)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to list community groups: %v", err), http.StatusInternalServerError)
			return
		}
		out := make([]map[string]interface{}, 0, len(subs))
		for _, s := range subs {
			out = append(out, map[string]interface{}{"jid": s.JID.String(), "name": s.Name, "announcement": s.IsDefaultSubGroup})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})

	// Marks messages as read (blue ticks); used by the Mac's zap watcher
	http.HandleFunc("/api/read", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			ChatJID    string   `json:"chat_jid"`
			Sender     string   `json:"sender"`
			MessageIDs []string `json:"message_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		chat, err := types.ParseJID(req.ChatJID)
		if err != nil || len(req.MessageIDs) == 0 {
			http.Error(w, "chat_jid and message_ids are required", http.StatusBadRequest)
			return
		}
		sender := types.EmptyJID
		if req.Sender != "" {
			if sender, err = types.ParseJID(req.Sender); err != nil {
				http.Error(w, "invalid sender", http.StatusBadRequest)
				return
			}
		}
		ids := make([]types.MessageID, len(req.MessageIDs))
		for i, id := range req.MessageIDs {
			ids[i] = types.MessageID(id)
		}

		w.Header().Set("Content-Type", "application/json")
		if err := client.MarkRead(context.Background(), ids, time.Now(), chat, sender); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
	})

	// Handler for setting a group photo from a local JPEG file
	http.HandleFunc("/api/group/photo", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			JID       string `json:"jid"`
			ImagePath string `json:"image_path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JID == "" || req.ImagePath == "" {
			http.Error(w, "JID and image path are required", http.StatusBadRequest)
			return
		}

		jid, err := types.ParseJID(req.JID)
		if err != nil || jid.Server != types.GroupServer {
			http.Error(w, "JID must be a group (@g.us)", http.StatusBadRequest)
			return
		}

		avatar, err := os.ReadFile(req.ImagePath)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to read image: %v", err), http.StatusBadRequest)
			return
		}
		// WhatsApp only accepts JPEG avatars
		if !bytes.HasPrefix(avatar, []byte{0xFF, 0xD8, 0xFF}) {
			http.Error(w, "Image must be a JPEG", http.StatusBadRequest)
			return
		}

		pictureID, err := client.SetGroupPhoto(context.Background(), jid, avatar)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to set group photo: %v", err), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":    true,
			"picture_id": pictureID,
		})
	})

	// Handler for changing an existing group's settings; only the fields sent are changed
	http.HandleFunc("/api/group/settings", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			JID           string  `json:"jid"`
			Name          *string `json:"name"`
			JoinApproval  *bool   `json:"join_approval"`
			AdminAddOnly  *bool   `json:"admin_add_only"`
			AdminEditOnly *bool   `json:"admin_edit_only"`
			AdminSendOnly *bool   `json:"admin_send_only"`
			Description   *string `json:"description"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JID == "" {
			http.Error(w, "JID is required", http.StatusBadRequest)
			return
		}

		jid, err := types.ParseJID(req.JID)
		if err != nil || jid.Server != types.GroupServer {
			http.Error(w, "JID must be a group (@g.us)", http.StatusBadRequest)
			return
		}

		ctx := context.Background()
		var errs []string
		if req.Name != nil {
			if err := client.SetGroupName(ctx, jid, *req.Name); err != nil {
				errs = append(errs, fmt.Sprintf("name: %v", err))
			}
		}
		if req.Description != nil {
			if err := client.SetGroupDescription(ctx, jid, *req.Description); err != nil {
				errs = append(errs, fmt.Sprintf("description: %v", err))
			}
		}
		if req.JoinApproval != nil {
			if err := client.SetGroupJoinApprovalMode(ctx, jid, *req.JoinApproval); err != nil {
				errs = append(errs, fmt.Sprintf("join_approval: %v", err))
			}
		}
		if req.AdminAddOnly != nil {
			mode := types.GroupMemberAddModeAllMember
			if *req.AdminAddOnly {
				mode = types.GroupMemberAddModeAdmin
			}
			if err := client.SetGroupMemberAddMode(ctx, jid, mode); err != nil {
				errs = append(errs, fmt.Sprintf("admin_add_only: %v", err))
			}
		}
		if req.AdminEditOnly != nil {
			if err := client.SetGroupLocked(ctx, jid, *req.AdminEditOnly); err != nil {
				errs = append(errs, fmt.Sprintf("admin_edit_only: %v", err))
			}
		}
		if req.AdminSendOnly != nil {
			if err := client.SetGroupAnnounce(ctx, jid, *req.AdminSendOnly); err != nil {
				errs = append(errs, fmt.Sprintf("admin_send_only: %v", err))
			}
		}

		current, err := client.GetGroupInfo(ctx, jid)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to read group info: %v (errors: %v)", err, errs), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":          len(errs) == 0,
			"errors":           errs,
			"jid":              current.JID.String(),
			"name":             current.Name,
			"join_approval":    current.IsJoinApprovalRequired,
			"member_add_mode":  current.MemberAddMode,
			"admin_edit_only":  current.IsLocked,
			"admin_send_only":  current.IsAnnounce,
			"description":      current.Topic,
			"participants":     len(current.Participants),
			"participant_jids": participantJIDs(current.Participants),
		})
	})

	// Handler for a group's invite link; reset revokes the current link and returns a new one
	// Handler that lists every group the account is in (straight from WhatsApp) and records the ones the
	// local store has never seen, since a chat only lands in the store when a message arrives in it
	http.HandleFunc("/api/groups", func(w http.ResponseWriter, r *http.Request) {
		groups, err := client.GetJoinedGroups(context.Background())
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to list groups: %v", err), http.StatusInternalServerError)
			return
		}
		out := make([]map[string]interface{}, 0, len(groups))
		for _, g := range groups {
			messageStore.db.Exec("INSERT OR IGNORE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)", g.JID.String(), g.Name, time.Time{})
			messageStore.db.Exec("UPDATE chats SET name = ? WHERE jid = ? AND (name IS NULL OR name = '' OR name = ?)", g.Name, g.JID.String(), g.JID.User)
			out = append(out, map[string]interface{}{"jid": g.JID.String(), "name": g.Name, "participants": len(g.Participants)})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})

	http.HandleFunc("/api/group/invite", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			JID   string `json:"jid"`
			Reset bool   `json:"reset"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JID == "" {
			http.Error(w, "JID is required", http.StatusBadRequest)
			return
		}

		jid, err := types.ParseJID(req.JID)
		if err != nil || jid.Server != types.GroupServer {
			http.Error(w, "JID must be a group (@g.us)", http.StatusBadRequest)
			return
		}

		link, err := client.GetGroupInviteLink(context.Background(), jid, req.Reset)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to get invite link: %v", err), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"jid":         jid.String(),
			"invite_link": link,
			"reset":       req.Reset,
		})
	})

	// Handler for changing group members: add, remove, promote (to admin) or demote
	http.HandleFunc("/api/group/participants", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			JID          string   `json:"jid"`
			Participants []string `json:"participants"`
			Action       string   `json:"action"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JID == "" || len(req.Participants) == 0 {
			http.Error(w, "JID and participants are required", http.StatusBadRequest)
			return
		}

		acoes := map[string]whatsmeow.ParticipantChange{
			"add":     whatsmeow.ParticipantChangeAdd,
			"remove":  whatsmeow.ParticipantChangeRemove,
			"promote": whatsmeow.ParticipantChangePromote,
			"demote":  whatsmeow.ParticipantChangeDemote,
		}
		acao, ok := acoes[req.Action]
		if !ok {
			http.Error(w, "action must be add, remove, promote or demote", http.StatusBadRequest)
			return
		}

		jid, err := types.ParseJID(req.JID)
		if err != nil || jid.Server != types.GroupServer {
			http.Error(w, "JID must be a group (@g.us)", http.StatusBadRequest)
			return
		}
		var membros []types.JID
		for _, m := range req.Participants {
			membro, err := types.ParseJID(m)
			if err != nil {
				http.Error(w, fmt.Sprintf("Invalid participant %s", m), http.StatusBadRequest)
				return
			}
			membros = append(membros, membro)
		}

		resultado, err := client.UpdateGroupParticipants(context.Background(), jid, membros, acao)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to update participants: %v", err), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"jid": jid.String(), "participants": resultado})
	})

	// Handler for leaving a group; a group left by its only member is gone
	http.HandleFunc("/api/group/leave", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			JID string `json:"jid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JID == "" {
			http.Error(w, "JID is required", http.StatusBadRequest)
			return
		}

		jid, err := types.ParseJID(req.JID)
		if err != nil || jid.Server != types.GroupServer {
			http.Error(w, "JID must be a group (@g.us)", http.StatusBadRequest)
			return
		}

		if err := client.LeaveGroup(context.Background(), jid); err != nil {
			http.Error(w, fmt.Sprintf("Failed to leave group: %v", err), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"jid": jid.String(), "left": true})
	})

	// Handler for joining a group by invite link (chat.whatsapp.com/<code>); preview only reads the group info
	http.HandleFunc("/api/group/join", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Link    string `json:"link"`
			Preview bool   `json:"preview"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Link == "" {
			http.Error(w, "Link is required", http.StatusBadRequest)
			return
		}
		code := strings.TrimSpace(req.Link)
		code = strings.TrimPrefix(code, "https://")
		code = strings.TrimPrefix(code, "chat.whatsapp.com/")
		code = strings.TrimPrefix(code, "invite/")
		if i := strings.IndexAny(code, "?/"); i >= 0 {
			code = code[:i]
		}

		ctx := context.Background()
		info, err := client.GetGroupInfoFromLink(ctx, code)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to read invite link: %v", err), http.StatusBadRequest)
			return
		}

		result := map[string]interface{}{
			"jid":           info.JID.String(),
			"name":          info.Name,
			"participants":  len(info.Participants),
			"join_approval": info.IsJoinApprovalRequired,
			"joined":        false,
		}
		if !req.Preview {
			// With join approval on, WhatsApp only files a request; the admin still has to accept it
			if _, err := client.JoinGroupWithLink(ctx, code); err != nil {
				http.Error(w, fmt.Sprintf("Failed to join group: %v", err), http.StatusInternalServerError)
				return
			}
			result["joined"] = !info.IsJoinApprovalRequired
			result["pending_approval"] = info.IsJoinApprovalRequired
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	})

	// Handler for downloading media
	http.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	})

	// Start the server
	serverAddr := fmt.Sprintf("127.0.0.1:%d", port)
	fmt.Printf("Starting REST API server on %s...\n", serverAddr)

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := http.ListenAndServe(serverAddr, nil); err != nil {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
}

func main() {
	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", "file:store/whatsapp.db?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}
	client.SetMediaHTTPClient(newMediaHTTPClient(90 * time.Second))

	// "whatsapp-bridge logout" unlinks this device from the phone and clears the session
	if len(os.Args) > 1 && os.Args[1] == "logout" {
		if client.Store.ID == nil {
			fmt.Println("No session to log out from")
			return
		}
		if err := client.Connect(); err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		if err := client.Logout(context.Background()); err != nil {
			logger.Errorf("Failed to log out: %v", err)
			return
		}
		fmt.Println("Logged out: device unlinked from the phone")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone
		// WHATSAPP_PAIR_PHONE (ex.: 5547988884574): também pede um código de pareamento, para aparelho sem câmera
		// (WhatsApp > Aparelhos conectados > Conectar com número de telefone). O código vai para pair-code.txt.
		pairPhone := os.Getenv("WHATSAPP_PAIR_PHONE")
		pairAsked := false
		for evt := range qrChan {
			if evt.Event == "code" && pairPhone != "" && !pairAsked {
				pairAsked = true
				if code, err := client.PairPhone(context.Background(), pairPhone, true, whatsmeow.PairClientChrome, "Chrome (Windows)"); err != nil {
					logger.Warnf("Failed to get pairing code: %v", err)
				} else {
					fmt.Println("\nPairing code:", code)
					_ = os.WriteFile("pair-code.txt", []byte(code+"\n"), 0o644)
				}
			}
			if evt.Event == "code" {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				// Also save it as an image, for when the terminal is too narrow or out of reach
				if err := qrcode.WriteFile(evt.Code, qrcode.Medium, 512, "qr.png"); err != nil {
					logger.Warnf("Failed to save qr.png: %v", err)
				}
			} else if evt.Event == "success" {
				os.Remove("qr.png")
				os.Remove("pair-code.txt")
				connected <- true
				break
			}
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// Start REST API server (WHATSAPP_BRIDGE_PORT lets one bridge run per account)
	port := 8080
	if p, err := strconv.Atoi(os.Getenv("WHATSAPP_BRIDGE_PORT")); err == nil && p > 0 {
		port = p
	}
	startRESTServer(client, messageStore, port)

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Update chat with latest message timestamp
			latestMsg := messages[0]
			if latestMsg == nil || latestMsg.Message == nil {
				continue
			}

			// Get timestamp from message info
			timestamp := time.Time{}
			if ts := latestMsg.Message.GetMessageTimestamp(); ts != 0 {
				timestamp = time.Unix(int64(ts), 0)
			} else {
				continue
			}

			messageStore.StoreChat(chatJID, name, timestamp)

			// Store messages
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				// Extract text content
				var content string
				if msg.Message.Message != nil {
					if conv := msg.Message.Message.GetConversation(); conv != "" {
						content = conv
					} else if ext := msg.Message.Message.GetExtendedTextMessage(); ext != nil {
						content = ext.GetText()
					}
				}

				// Extract media info
				var mediaType, filename, url, directPath string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
				}

				// Log the message content for debugging
				logger.Infof("Message content: %v, Media Type: %v", content, mediaType)

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				// Determine sender
				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						sender = *msg.Message.Key.Participant
					} else if isFromMe {
						sender = client.Store.ID.User
					} else {
						sender = jid.User
					}
				} else {
					sender = jid.User
				}

				// Store message
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					directPath,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					// Log successful message storage
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, mediaType, filename, content)
					} else {
						logger.Infof("Stored message: [%s] %s -> %s: %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, content)
					}
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		fmt.Println("Failed to build history sync request.")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		fmt.Printf("Failed to request history sync: %v\n", err)
	} else {
		fmt.Println("History sync requested. Waiting for server response...")
	}
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

// participantJIDs lists who is in the group, so members can be removed before leaving
func participantJIDs(ps []types.GroupParticipant) []map[string]interface{} {
	lista := make([]map[string]interface{}, 0, len(ps))
	for _, p := range ps {
		lista = append(lista, map[string]interface{}{"jid": p.JID.String(), "phone": p.PhoneNumber.String(), "admin": p.IsAdmin, "super_admin": p.IsSuperAdmin})
	}
	return lista
}
