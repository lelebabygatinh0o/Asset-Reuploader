package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	addr      = "127.0.0.1:38073"
	cacheFile = "mapa.json"
	maxSize   = 20 << 20 // limite do Open Cloud
)

type Config struct {
	Cookie      string `json:"cookie"`      // conta DONA dos assets originais
	APIKey      string `json:"apiKey"`      // conta/grupo de DESTINO
	CreatorType string `json:"creatorType"` // "user" ou "group"
	CreatorID   string `json:"creatorId"`   // id do destino
	Token       string `json:"token"`       // senha entre plugin e programa
}

type Info struct {
	Name    string `json:"name"`
	TypeID  int    `json:"typeId"`
	Creator struct {
		Type     string `json:"type"`
		TargetID int64  `json:"targetId"`
	} `json:"creator"`
}

var (
	cfg    Config
	mu     sync.Mutex // um envio por vez
	cache  = map[string]string{}
	client = &http.Client{
		Timeout: 60 * time.Second,
		// nunca segue redirect sozinho: assim cookie e chave não vazam para outro host
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
)

// do executa a requisição e repete somente em caso de 429 (limite de taxa).
func do(method, url string, body []byte, h map[string]string) ([]byte, error) {
	for try := 0; ; try++ {
		req, err := http.NewRequest(method, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, maxSize+1))
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		if res.StatusCode == 429 && try < 3 {
			wait, _ := strconv.Atoi(res.Header.Get("Retry-After"))
			time.Sleep(time.Duration(max(wait, 5*(try+1))) * time.Second)
			continue
		}
		if res.StatusCode != 200 {
			return nil, fmt.Errorf("%s: HTTP %d: %.300s", req.URL.Host, res.StatusCode, data)
		}
		if len(data) > maxSize {
			return nil, errors.New("arquivo maior que 20 MB")
		}
		return data, nil
	}
}

func cookie() map[string]string {
	return map[string]string{"Cookie": ".ROBLOSECURITY=" + cfg.Cookie}
}

func info(id string) (Info, error) {
	data, err := do("GET", "https://develop.roblox.com/v1/assets?assetIds="+id, nil, cookie())
	if err != nil {
		return Info{}, err
	}
	var out struct{ Data []Info }
	if err := json.Unmarshal(data, &out); err != nil {
		return Info{}, err
	}
	if len(out.Data) == 0 {
		return Info{}, errors.New("asset não encontrado ou sem acesso")
	}
	return out.Data[0], nil
}

func download(id string) ([]byte, error) {
	data, err := do("GET", "https://assetdelivery.roblox.com/v1/assetId/"+id, nil, cookie())
	if err != nil {
		return nil, err
	}
	var out struct{ Location string }
	if err := json.Unmarshal(data, &out); err != nil || !strings.HasPrefix(out.Location, "https://") {
		return nil, fmt.Errorf("download negado: %.300s", data)
	}
	file, err := do("GET", out.Location, nil, nil) // CDN: sem cookie
	if err != nil {
		return nil, err
	}
	if len(file) > 2 && file[0] == 0x1f && file[1] == 0x8b {
		z, err := gzip.NewReader(bytes.NewReader(file))
		if err != nil {
			return nil, err
		}
		return io.ReadAll(io.LimitReader(z, maxSize))
	}
	return file, nil
}

// kind converte o tipo numérico do Roblox no tipo e content-type do Open Cloud.
func kind(typeID int, file []byte) (string, string, error) {
	switch typeID {
	case 24:
		return "Animation", "model/x-rbxm", nil
	case 4:
		return "Mesh", "model/x-file-mesh-data", nil
	case 3:
		if bytes.HasPrefix(file, []byte("OggS")) {
			return "Audio", "audio/ogg", nil
		}
		return "Audio", "audio/mpeg", nil
	case 1:
		t := http.DetectContentType(file)
		if t != "image/png" && t != "image/jpeg" && t != "image/bmp" {
			return "", "", fmt.Errorf("imagem em formato não aceito: %s", t)
		}
		return "Image", t, nil
	}
	return "", "", fmt.Errorf("tipo de asset %d não suportado", typeID)
}

func upload(in Info, file []byte) (string, error) {
	assetType, mime, err := kind(in.TypeID, file)
	if err != nil {
		return "", err
	}
	name := []rune(in.Name)
	if len(name) > 50 {
		name = name[:50]
	}
	meta, _ := json.Marshal(map[string]any{
		"assetType":       assetType,
		"displayName":     string(name),
		"description":     "Reupload",
		"creationContext": map[string]any{"creator": map[string]string{cfg.CreatorType + "Id": cfg.CreatorID}},
	})

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("request", string(meta))
	ph := textproto.MIMEHeader{}
	ph.Set("Content-Disposition", `form-data; name="fileContent"; filename="asset"`)
	ph.Set("Content-Type", mime)
	part, err := w.CreatePart(ph)
	if err != nil {
		return "", err
	}
	part.Write(file)
	w.Close()

	key := map[string]string{"x-api-key": cfg.APIKey, "Content-Type": w.FormDataContentType()}
	data, err := do("POST", "https://apis.roblox.com/assets/v1/assets", buf.Bytes(), key)
	if err != nil {
		return "", err
	}

	var op struct {
		Path     string
		Done     bool
		Error    *struct{ Message string }
		Response struct {
			AssetID string `json:"assetId"`
		}
	}
	for i := 0; i < 20; i++ {
		if err := json.Unmarshal(data, &op); err != nil {
			return "", err
		}
		if op.Error != nil {
			return "", errors.New(op.Error.Message)
		}
		if op.Done && op.Response.AssetID != "" {
			return op.Response.AssetID, nil
		}
		time.Sleep(2 * time.Second)
		data, err = do("GET", "https://apis.roblox.com/assets/v1/"+op.Path, nil, key)
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("envio sem confirmação (%s): confira no Creator Hub antes de repetir", op.Path)
}

func reupload(id string) (string, error) {
	mu.Lock()
	defer mu.Unlock()
	if n, ok := cache[id]; ok {
		return n, nil
	}
	in, err := info(id)
	if err != nil {
		return "", err
	}
	file, err := download(id)
	if err != nil {
		return "", err
	}
	newID, err := upload(in, file)
	if err != nil {
		return "", err
	}
	cache[id] = newID
	data, _ := json.MarshalIndent(cache, "", "  ")
	if err := os.WriteFile(cacheFile, data, 0600); err != nil {
		log.Println("não salvou o mapa:", err)
	}
	log.Printf("%s -> %s (%s)", id, newID, in.Name)
	return newID, nil
}

func handle(w http.ResponseWriter, r *http.Request) {
	// só aceita o plugin local; o token barra sites abertos no navegador
	if r.Method != "POST" || r.Host != addr && r.Host != "localhost:38073" || r.Header.Get("X-Token") != cfg.Token {
		http.Error(w, "negado", http.StatusForbidden)
		return
	}
	id := r.URL.Query().Get("id")
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		http.Error(w, "id inválido", http.StatusBadRequest)
		return
	}
	newID, err := reupload(id)
	res := map[string]string{"newId": newID}
	if err != nil {
		log.Println(id, err)
		res = map[string]string{"error": err.Error()}
	}
	json.NewEncoder(w).Encode(res)
}

func main() {
	data, err := os.ReadFile("config.json")
	if err != nil {
		log.Fatal("crie o config.json: ", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatal("config.json inválido: ", err)
	}
	if cfg.Cookie == "" || cfg.APIKey == "" || cfg.CreatorID == "" || len(cfg.Token) < 8 ||
		(cfg.CreatorType != "user" && cfg.CreatorType != "group") {
		log.Fatal("config.json incompleto (token precisa de 8+ caracteres)")
	}
	if old, err := os.ReadFile(cacheFile); err == nil {
		if err := json.Unmarshal(old, &cache); err != nil {
			log.Fatal("mapa.json corrompido: ", err)
		}
	}
	http.HandleFunc("/reupload", handle)
	log.Println("rodando em http://" + addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}