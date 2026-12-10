// AIKON-VXP server: raw TCP (no HTTP, no TLS) so a Nokia 210 can talk to it.
//
// First line from the phone decides what happens:
//
//	"V <n>\n" + n bytes of AMR audio -> transcribed with whisper.cpp, text reply
//	"Q <text>\n"                      -> chat message, answered by Gemini or Groq (free tiers)
//	"GET ..."                         -> tiny HTTP pong, for a browser check
//
// The server replies with plain ASCII and closes the connection.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxAudio = 400000

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

var (
	whisperBin = env("WHISPER_BIN", "/opt/whisper/whisper-cli")
	whisperMdl = env("WHISPER_MODEL", "/opt/whisper/ggml-tiny.bin")
	ffmpegBin  = env("FFMPEG_BIN", "ffmpeg")

	geminiKey   = os.Getenv("GEMINI_API_KEY")
	geminiModel = env("GEMINI_MODEL", "gemini-2.5-flash")
	customURL   = os.Getenv("CUSTOM_API_URL") // any OpenAI-compatible endpoint, e.g. https://host/v1/chat/completions
	customKey   = os.Getenv("CUSTOM_API_KEY")
	customModel = os.Getenv("CUSTOM_MODEL")
	groqKey     = os.Getenv("GROQ_API_KEY")
	groqModel   = env("GROQ_MODEL", "llama-3.3-70b-versatile")
)

// short rolling memory so follow-up messages make sense (one phone = one user)
var (
	histMu sync.Mutex
	hist   [][2]string // {role, text}
)

const histKeep = 16

// ---- permanent storage: every message appended to DATA_DIR/chat.jsonl (put DATA_DIR on a Railway volume) ----
var dataDir = env("DATA_DIR", "/data")

type rec struct {
	T    string `json:"t"`
	Role string `json:"role"`
	Text string `json:"text"`
}

func storePath() string { return filepath.Join(dataDir, "chat.jsonl") }

func storeAppend(role, text string) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Printf("store: %v", err)
		return
	}
	f, err := os.OpenFile(storePath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("store: %v", err)
		return
	}
	defer f.Close()
	b, _ := json.Marshal(rec{time.Now().UTC().Format(time.RFC3339), role, text})
	f.Write(append(b, '\n'))
}

func storeAll() []rec {
	f, err := os.Open(storePath())
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []rec
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var r rec
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

func storeText(last int) string {
	all := storeAll()
	if last > 0 && len(all) > last {
		all = all[len(all)-last:]
	}
	var sb strings.Builder
	for _, r := range all {
		who := "You"
		if r.Role != "user" {
			who = "AI"
		}
		fmt.Fprintf(&sb, "[%s] %s: %s\n", r.T, who, r.Text)
	}
	return sb.String()
}

// ---- generated files: any fenced code block in an AI reply (```html ... ```, say) is
// saved under DATA_DIR/files and handed back as a link the phone's browser can open ----
var publicURL = os.Getenv("PUBLIC_URL") // e.g. http://metro.proxy.rlwy.net:14098, no trailing slash

type fileRec struct {
	ID    string `json:"id"`
	Ext   string `json:"ext"`
	Lang  string `json:"lang"`
	Bytes int    `json:"bytes"`
	T     string `json:"t"`
}

func filesDir() string { return filepath.Join(dataDir, "files") }

func extFor(lang string) string {
	switch strings.ToLower(lang) {
	case "html", "htm":
		return "html"
	case "css":
		return "css"
	case "js", "javascript":
		return "js"
	case "":
		return "txt"
	default:
		return "txt"
	}
}

func saveFile(lang, content string) (fileRec, error) {
	if err := os.MkdirAll(filesDir(), 0o755); err != nil {
		return fileRec{}, err
	}
	b := make([]byte, 4)
	rand.Read(b)
	id := hex.EncodeToString(b)
	ext := extFor(lang)
	if err := os.WriteFile(filepath.Join(filesDir(), id+"."+ext), []byte(content), 0o644); err != nil {
		return fileRec{}, err
	}
	rec := fileRec{ID: id, Ext: ext, Lang: lang, Bytes: len(content), T: time.Now().UTC().Format(time.RFC3339)}
	f, err := os.OpenFile(filepath.Join(dataDir, "files.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		b, _ := json.Marshal(rec)
		f.Write(append(b, '\n'))
		f.Close()
	}
	return rec, nil
}

func listFiles() []fileRec {
	f, err := os.Open(filepath.Join(dataDir, "files.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []fileRec
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r fileRec
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

var fenceRE = regexp.MustCompile("(?s)```([a-zA-Z0-9]*)\\n(.*?)```")

// extractFiles pulls fenced code blocks out of an AI reply, saves each as a file, and
// replaces it with a short note + link so the tiny phone screen isn't flooded with code.
func extractFiles(ans string) string {
	return fenceRE.ReplaceAllStringFunc(ans, func(block string) string {
		m := fenceRE.FindStringSubmatch(block)
		lang, code := m[1], m[2]
		rec, err := saveFile(lang, code)
		if err != nil {
			return "\n[could not save that file]\n"
		}
		if publicURL != "" {
			return fmt.Sprintf("\n[file saved: %s/f/%s.%s]\n", publicURL, rec.ID, rec.Ext)
		}
		return fmt.Sprintf("\n[file saved (%d bytes), ask for the export link to get it]\n", rec.Bytes)
	})
}

func loadMemory() {
	all := storeAll()
	if len(all) > histKeep {
		all = all[len(all)-histKeep:]
	}
	for _, r := range all {
		hist = append(hist, [2]string{r.Role, r.Text})
	}
	log.Printf("memory: loaded %d messages from %s", len(all), storePath())
}

func histSnapshot() [][2]string {
	histMu.Lock()
	defer histMu.Unlock()
	return append([][2]string(nil), hist...)
}

func histAdd(role, text string) {
	histMu.Lock()
	defer histMu.Unlock()
	hist = append(hist, [2]string{role, text})
	if len(hist) > histKeep {
		hist = hist[len(hist)-histKeep:]
	}
}

const sysPrompt = "You are AIKON, a helpful assistant chatting with someone on a Nokia feature phone with a tiny screen. " +
	"Reply in plain ASCII text only (no markdown, no emoji, no tables), concise: at most about 600 characters unless asked for more. " +
	"Background, so you don't need to ask: the person talking to you is Sizuka, an independent developer in Bangladesh. " +
	"He built you himself as a hobby project called AIKON, running as a native app on a real Nokia 210 feature phone " +
	"(a MediaTek 'MRE' .vxp app, written in C). You (this chat) are the brain behind that app, reached over the phone's " +
	"mobile data. The phone has no real keyboard or touchscreen, voice notes are converted to text by recording a short " +
	"video clip and extracting the audio, and chat history is saved permanently on the server with export and per-chat " +
	"file-history features already built. Treat Sizuka as the builder and owner of this whole system, not a stranger."

func postJSON(url string, hdr map[string]string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	cl := &http.Client{Timeout: 170 * time.Second} // self-hosted CPU model can be slow
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return fmt.Errorf("http %d: %.200s", resp.StatusCode, raw)
	}
	return json.Unmarshal(raw, out)
}

func openAIChat(url, key, model, q string) (string, error) {
	msgs := []map[string]string{{"role": "system", "content": sysPrompt}}
	for _, h := range histSnapshot() {
		msgs = append(msgs, map[string]string{"role": h[0], "content": h[1]})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": q})
	var out struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	err := postJSON(url, map[string]string{"Authorization": "Bearer " + key},
		map[string]any{"model": model, "max_tokens": 600, "messages": msgs}, &out)
	if err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("empty reply")
	}
	return asciiOnly(out.Choices[0].Message.Content), nil
}

func geminiChat(q string) (string, error) {
	var contents []map[string]any
	for _, h := range histSnapshot() {
		role := "user"
		if h[0] == "assistant" {
			role = "model"
		}
		contents = append(contents, map[string]any{"role": role, "parts": []map[string]string{{"text": h[1]}}})
	}
	contents = append(contents, map[string]any{"role": "user", "parts": []map[string]string{{"text": q}}})
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct{ Text string } `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	err := postJSON("https://generativelanguage.googleapis.com/v1beta/models/"+geminiModel+":generateContent",
		map[string]string{"x-goog-api-key": geminiKey},
		map[string]any{
			"systemInstruction": map[string]any{"parts": []map[string]string{{"text": sysPrompt}}},
			"contents":          contents,
			"generationConfig":  map[string]any{"maxOutputTokens": 600},
		}, &out)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	if len(out.Candidates) > 0 {
		for _, p := range out.Candidates[0].Content.Parts {
			sb.WriteString(p.Text)
		}
	}
	if sb.Len() == 0 {
		return "", fmt.Errorf("empty reply")
	}
	return asciiOnly(sb.String()), nil
}

const localBrainURL = "http://aikon-brain.railway.internal:8080/v1/chat/completions"

// each configured brain, tried in order; the self-hosted one always goes last as a
// free, no-account fallback that can't be rate-limited or retired out from under us.
func brains() []func(string) (string, error) {
	var bs []func(string) (string, error)
	if customURL != "" {
		bs = append(bs, func(q string) (string, error) { return openAIChat(customURL, customKey, customModel, q) })
	}
	if groqKey != "" {
		bs = append(bs, func(q string) (string, error) {
			return openAIChat("https://api.groq.com/openai/v1/chat/completions", groqKey, groqModel, q)
		})
	}
	if geminiKey != "" {
		bs = append(bs, geminiChat)
	}
	bs = append(bs, func(q string) (string, error) { return openAIChat(localBrainURL, "none", "qwen2.5-coder-1.5b", q) })
	return bs
}

// chat tries each configured brain in turn, falling back to the self-hosted one
// (always available, no account needed) if an outside free service is down,
// rate-limited, or has retired the model we asked for.
func chat(q string) (string, error) {
	if strings.EqualFold(q, "/new") {
		histMu.Lock()
		hist = nil
		histMu.Unlock()
		return "(memory cleared)", nil
	}
	var ans string
	var err error
	for _, b := range brains() {
		ans, err = b(q)
		if err == nil {
			break
		}
		log.Printf("brain failed, trying next: %v", err)
	}
	if err == nil {
		histAdd("user", q)
		histAdd("assistant", ans)
		storeAppend("user", q)
		storeAppend("assistant", ans)
	}
	return ans, err
}

// asciiOnly keeps printable ASCII so the phone's font can draw it.
func asciiOnly(s string) string {
	var b strings.Builder
	for _, r := range strings.Join(strings.Fields(s), " ") {
		if r >= 32 && r < 127 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func transcribe(audio []byte) (string, error) {
	dir, err := os.MkdirTemp("", "aikon")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	amr := filepath.Join(dir, "in.bin") // AMR or 3GP video; ffmpeg detects the format
	wav := filepath.Join(dir, "in.wav")
	if err := os.WriteFile(amr, audio, 0o600); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ffmpegBin, "-y", "-loglevel", "error",
		"-i", amr, "-vn", "-ar", "16000", "-ac", "1", wav).CombinedOutput(); err != nil {
		return "", fmt.Errorf("ffmpeg: %v: %s", err, out)
	}
	out, err := exec.CommandContext(ctx, whisperBin, "-m", whisperMdl, "-f", wav,
		"-l", "auto", "-nt", "-np").Output()
	if err != nil {
		return "", fmt.Errorf("whisper: %v", err)
	}
	return asciiOnly(string(out)), nil
}

func handle(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Minute)) // phones on 2G upload at only ~2 KB/s
	r := bufio.NewReaderSize(c, 4096)
	line, err := r.ReadString('\n')
	if err != nil {
		return
	}
	line = strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(line, "V "):
		n, err := strconv.Atoi(strings.TrimSpace(line[2:]))
		if err != nil || n <= 0 || n > maxAudio {
			fmt.Fprint(c, "bad size")
			return
		}
		buf := make([]byte, n)
		log.Printf("voice upload starting: %d bytes", n)
		if got, err := io.ReadFull(r, buf); err != nil {
			log.Printf("voice upload incomplete: %d/%d bytes: %v", got, n, err)
			return
		}
		text, err := transcribe(buf)
		if err != nil {
			log.Printf("voice error: %v", err)
			return // empty reply -> phone shows "[voice failed]"
		}
		log.Printf("voice %d bytes -> %q", n, text)
		fmt.Fprint(c, text)
	case strings.HasPrefix(line, "Q "):
		q := strings.TrimSpace(line[2:])
		log.Printf("chat message (%d chars)", len(q))
		ans, err := chat(q)
		if err != nil {
			log.Printf("chat error: %v", err)
			fmt.Fprint(c, "(AI is busy, try again)")
			return
		}
		ans = extractFiles(ans)
		if len(ans) > 900 {
			ans = ans[:900]
		}
		fmt.Fprint(c, ans)
	case strings.HasPrefix(line, "GET /f/"):
		name := strings.TrimPrefix(strings.Fields(line)[1], "/f/")
		data, err := os.ReadFile(filepath.Join(filesDir(), filepath.Base(name)))
		if err != nil {
			fmt.Fprint(c, "HTTP/1.1 404 Not Found\r\nConnection: close\r\n\r\nnot found")
			return
		}
		ct := "text/plain"
		switch {
		case strings.HasSuffix(name, ".html") || strings.HasSuffix(name, ".htm"):
			ct = "text/html"
		case strings.HasSuffix(name, ".css"):
			ct = "text/css"
		case strings.HasSuffix(name, ".js"):
			ct = "application/javascript"
		}
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: %s; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", ct, len(data))
		c.Write(data)
	case strings.HasPrefix(line, "GET "):
		body := "pong from AIKON-VXP server " + time.Now().UTC().Format(time.RFC3339) + "\n"
		k := os.Getenv("EXPORT_KEY")
		switch {
		case k != "" && strings.HasPrefix(line, "GET /export?key="+k):
			body = storeText(0)
			if strings.Contains(line, "fmt=json") {
				var sb strings.Builder
				for _, r := range storeAll() {
					b, _ := json.Marshal(r)
					sb.Write(b)
					sb.WriteByte('\n')
				}
				body = sb.String()
			}
		case k != "" && strings.HasPrefix(line, "GET /files?key="+k):
			var sb strings.Builder
			fs := listFiles()
			fmt.Fprintf(&sb, "%d files made in this chat:\n\n", len(fs))
			for i := len(fs) - 1; i >= 0; i-- {
				r := fs[i]
				link := r.ID + "." + r.Ext
				if publicURL != "" {
					link = publicURL + "/f/" + link
				}
				fmt.Fprintf(&sb, "[%s] %s (%d bytes) - %s\n", r.T, r.Lang, r.Bytes, link)
			}
			body = sb.String()
		}
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	}
}

func main() {
	ln, err := net.Listen("tcp", ":"+env("PORT", "8080"))
	if err != nil {
		log.Fatal(err)
	}
	loadMemory()
	log.Printf("AIKON-VXP server listening on %s", ln.Addr())
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go handle(c)
	}
}
