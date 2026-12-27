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
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	addr      = "127.0.0.1:38073"
	cacheFile = "mapa.json"
	maxSize   = 20 << 20
)

type Config struct {
	Cookie      string `json:"cookie"`
	APIKey      string `json:"apiKey"`
	CreatorType string `json:"creatorType"`
	CreatorID   string `json:"creatorId"`
	Token       string `json:"token"`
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
	cfg       Config
	mu        sync.Mutex
	cache     = map[string]string{}
	logMu     sync.Mutex
	logLines  []string
	logMax    = 400
	startTime = time.Now()
	client    = &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

func appendLog(line string) {
	logMu.Lock()
	defer logMu.Unlock()
	logLines = append(logLines, time.Now().Format("15:04:05")+" "+line)
	if len(logLines) > logMax {
		logLines = logLines[len(logLines)-logMax:]
	}
}

type logWriter struct{}

func (logWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line != "" {
			appendLog(line)
		}
	}
	return len(p), nil
}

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
	file, err := do("GET", out.Location, nil, nil)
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
		"assetType":   assetType,
		"displayName": string(name),
		"description": "Reupload",
		"creationContext": map[string]any{
			"creator": map[string]string{cfg.CreatorType + "Id": cfg.CreatorID},
		},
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
	return "", fmt.Errorf("envio sem confirmação (%s): confira no Creator Hub", op.Path)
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
	if err := os.WriteFile(cachePath(), data, 0600); err != nil {
		log.Println("não salvou o mapa:", err)
	}
	log.Printf("%s -> %s (%s)", id, newID, in.Name)
	return newID, nil
}

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func configPath() string {
	p := filepath.Join(exeDir(), "config.json")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return "config.json"
}

func cachePath() string {
	p := filepath.Join(exeDir(), cacheFile)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return cacheFile
}

func openBrowser(url string) {
	time.Sleep(500 * time.Millisecond)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func tokenOK(r *http.Request) bool {
	return r.Header.Get("X-Token") == cfg.Token
}

// ===== endpoints =====

func handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(indexHTML))
}

func handleReupload(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || (r.Host != addr && r.Host != "localhost:38073") || !tokenOK(r) {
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

func handleAPIReupload(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || !tokenOK(r) {
		http.Error(w, "negado", http.StatusForbidden)
		return
	}
	var req struct{ ID string `json:"id"` }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "json inválido", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := strconv.ParseUint(req.ID, 10, 64); err != nil {
		json.NewEncoder(w).Encode(map[string]string{"error": "id inválido"})
		return
	}
	newID, err := reupload(req.ID)
	if err != nil {
		log.Println(req.ID, err)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"newId": newID})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	cached := len(cache)
	mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":          true,
		"uptime":      int(time.Since(startTime).Seconds()),
		"creatorType": cfg.CreatorType,
		"creatorId":   cfg.CreatorID,
		"cached":      cached,
	})
}

func handleLogs(w http.ResponseWriter, r *http.Request) {
	logMu.Lock()
	copy := append([]string(nil), logLines...)
	logMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"lines": copy})
}

func main() {
	log.SetOutput(io.MultiWriter(os.Stdout, logWriter{}))

	data, err := os.ReadFile(configPath())
	if err != nil {
		log.Println("ERRO: config.json não encontrado ao lado do executável")
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, "<html><body style='font-family:sans-serif;background:#111;color:#eee;padding:40px'>")
			fmt.Fprintf(w, "<h1>Configuração ausente</h1>")
			fmt.Fprintf(w, "<p>Crie <code>config.json</code> na mesma pasta do executável com: <code>cookie</code>, <code>apiKey</code>, <code>creatorType</code>, <code>creatorId</code>, <code>token</code>.</p>")
			fmt.Fprintf(w, "</body></html>")
		})
		go openBrowser("http://" + addr)
		log.Fatal(http.ListenAndServe(addr, nil))
		return
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatal("config.json inválido: ", err)
	}
	if cfg.Cookie == "" || cfg.APIKey == "" || cfg.CreatorID == "" || len(cfg.Token) < 8 ||
		(cfg.CreatorType != "user" && cfg.CreatorType != "group") {
		log.Fatal("config.json incompleto (token precisa de 8+ caracteres)")
	}
	if old, err := os.ReadFile(cachePath()); err == nil {
		if err := json.Unmarshal(old, &cache); err != nil {
			log.Fatal("mapa.json corrompido: ", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/reupload", handleReupload)
	mux.HandleFunc("/api/reupload", handleAPIReupload)
	mux.HandleFunc("/api/health", handleHealth)
	mux.HandleFunc("/api/logs", handleLogs)

	url := "http://" + addr
	log.Println("rodando em", url)
	go openBrowser(url)
	log.Fatal(http.ListenAndServe(addr, mux))
}

const indexHTML = `<!doctype html>
<html lang="pt-BR">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Asset Reuploader</title>
<style>
:root{--bg:#111;--panel:#1b1b1d;--text:#e6e6e6;--muted:#888;--accent:#4c8bf5;--ok:#4caf50;--err:#e53935;--border:#2c2c30}
*{box-sizing:border-box}
body{margin:0;font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;background:var(--bg);color:var(--text)}
header{padding:16px 20px;border-bottom:1px solid var(--border);display:flex;align-items:center;gap:12px}
header h1{font-size:18px;margin:0}
.badge{font-size:12px;padding:2px 8px;border-radius:999px;background:#333;color:var(--muted)}
.badge.ok{background:rgba(76,175,80,.15);color:var(--ok)}
.badge.err{background:rgba(229,57,53,.15);color:var(--err)}
main{padding:20px;max-width:900px;margin:0 auto;display:grid;gap:20px}
section{background:var(--panel);border:1px solid var(--border);border-radius:8px;padding:16px}
section h2{font-size:14px;text-transform:uppercase;letter-spacing:.08em;color:var(--muted);margin:0 0 12px}
label{display:block;font-size:13px;color:var(--muted);margin-bottom:4px}
input,textarea{width:100%;background:#0c0c0e;color:var(--text);border:1px solid var(--border);border-radius:6px;padding:8px 10px;font:inherit;font-size:14px}
input:focus,textarea:focus{outline:2px solid var(--accent);outline-offset:-1px;border-color:var(--accent)}
button{background:var(--accent);color:#fff;border:0;border-radius:6px;padding:9px 16px;font:inherit;font-weight:600;cursor:pointer}
button:disabled{opacity:.5;cursor:not-allowed}
button.ghost{background:#2a2a30}
.row{display:flex;gap:8px}
.row>*{flex:1}
.row>button{flex:0 0 auto}
table{width:100%;border-collapse:collapse;font-size:13px}
th,td{text-align:left;padding:6px 8px;border-bottom:1px solid var(--border)}
th{color:var(--muted);font-weight:600}
td.ok{color:var(--ok)}
td.err{color:var(--err);font-family:ui-monospace,Menlo,Consolas,monospace;font-size:12px}
pre{margin:0;font-family:ui-monospace,Menlo,Consolas,monospace;font-size:12px;color:#bbb;max-height:260px;overflow:auto;white-space:pre-wrap;word-break:break-word}
.hint{font-size:12px;color:var(--muted);margin-top:6px}
.actions{display:flex;gap:8px;margin-top:12px}
</style>
</head>
<body>
<header>
<h1>Asset Reuploader</h1>
<span id="status" class="badge">verificando...</span>
</header>
<main>
<section>
<h2>Token</h2>
<div class="row">
<div>
<label for="token">Token do config.json</label>
<input id="token" type="password" placeholder="o mesmo de config.json" autocomplete="off">
</div>
<button id="saveToken" class="ghost">Salvar</button>
</div>
<div class="hint">Fica salvo no navegador (localStorage). Use o mesmo valor do campo "token" do config.json.</div>
</section>
<section>
<h2>Reupload individual</h2>
<div class="row">
<div>
<label for="assetId">ID do asset</label>
<input id="assetId" type="text" inputmode="numeric" placeholder="123456789">
</div>
<button id="sendOne">Reupload</button>
</div>
</section>
<section>
<h2>Lote</h2>
<label for="batch">IDs (um por linha)</label>
<textarea id="batch" rows="5" placeholder="123456&#10;789012&#10;345678"></textarea>
<div class="actions">
<button id="sendBatch">Enviar lote</button>
<button id="clearBatch" class="ghost">Limpar</button>
</div>
</section>
<section>
<h2>Resultados</h2>
<table>
<thead><tr><th>ID</th><th>Status</th><th>Novo ID / Erro</th></tr></thead>
<tbody id="results"><tr><td colspan="3" style="color:var(--muted)">Nenhum envio ainda.</td></tr></tbody>
</table>
</section>
<section>
<h2>Logs do servidor</h2>
<pre id="logs">(vazio)</pre>
</section>
</main>
<script>
(function(){
var tokenInput=document.getElementById('token');
var statusEl=document.getElementById('status');
var resultsTbody=document.getElementById('results');
var logsEl=document.getElementById('logs');
var assetInput=document.getElementById('assetId');
var batchArea=document.getElementById('batch');
var sendOneBtn=document.getElementById('sendOne');
var sendBatchBtn=document.getElementById('sendBatch');
var emptyRow=true;
tokenInput.value=localStorage.getItem('reuploader_token')||'';
document.getElementById('saveToken').onclick=function(){
localStorage.setItem('reuploader_token',tokenInput.value.trim());
flash('Token salvo.');
};
function flash(msg){statusEl.textContent=msg;statusEl.className='badge';setTimeout(refreshStatus,1500);}
function getToken(){return tokenInput.value.trim();}
function api(method,path,body){
var headers={'X-Token':getToken()};
if(body!==undefined)headers['Content-Type']='application/json';
return fetch(path,{method:method,headers:headers,body:body?JSON.stringify(body):undefined})
.then(function(r){return r.text().then(function(t){
var data;try{data=JSON.parse(t);}catch(e){data={raw:t};}
return{ok:r.ok,status:r.status,data:data};
});});
}
function refreshStatus(){
fetch('/api/health').then(function(r){return r.json();}).then(function(d){
statusEl.textContent=d.ok?'servidor online':'servidor com problema';
statusEl.className='badge '+(d.ok?'ok':'err');
}).catch(function(){
statusEl.textContent='servidor offline';
statusEl.className='badge err';
});
}
function addRow(id,ok,detail){
if(emptyRow){resultsTbody.innerHTML='';emptyRow=false;}
var tr=document.createElement('tr');
var tdId=document.createElement('td');tdId.textContent=id;
var tdSt=document.createElement('td');tdSt.textContent=ok?'ok':'erro';tdSt.className=ok?'ok':'err';
var tdDet=document.createElement('td');tdDet.textContent=detail;tdDet.className=ok?'ok':'err';
tr.appendChild(tdId);tr.appendChild(tdSt);tr.appendChild(tdDet);
resultsTbody.insertBefore(tr,resultsTbody.firstChild);
}
function sendOne(id){
if(!/^\d+$/.test(id)){flash('ID inválido');return Promise.resolve();}
sendOneBtn.disabled=true;
return api('POST','/api/reupload',{id:id}).then(function(r){
if(r.ok&&r.data.newId){addRow(id,true,r.data.newId);}
else{addRow(id,false,r.data.error||('HTTP '+r.status));}
}).catch(function(e){addRow(id,false,String(e));}).then(function(){
sendOneBtn.disabled=false;
});
}
sendOneBtn.onclick=function(){sendOne(assetInput.value.trim());assetInput.value='';assetInput.focus();};
sendBatchBtn.onclick=function(){
var ids=batchArea.value.split(/\s+/).map(function(s){return s.trim();}).filter(Boolean);
if(ids.length===0){flash('Nada para enviar');return;}
sendBatchBtn.disabled=true;
var i=0;
function next(){if(i>=ids.length){sendBatchBtn.disabled=false;return;}sendOne(ids[i++]).then(next);}
next();
};
document.getElementById('clearBatch').onclick=function(){batchArea.value='';};
function refreshLogs(){
fetch('/api/logs').then(function(r){return r.json();}).then(function(d){
if(d.lines&&d.lines.length)logsEl.textContent=d.lines.join('\n');
}).catch(function(){});
}
setInterval(refreshStatus,3000);
setInterval(refreshLogs,2000);
refreshStatus();
refreshLogs();
})();
</script>
</body>
</html>`
