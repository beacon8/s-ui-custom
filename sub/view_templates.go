package sub

import "html/template"

const viewCSS = `
:root{--bg:#f4f6f9;--card:#fff;--text:#1f2329;--muted:#6b7280;--line:#e8ebf0;--brand:#2563eb;--brand-soft:#eef4ff;--warn:#b45309;--warn-bg:#fff7e6;--danger:#b42318;--danger-bg:#fef3f2;--ok:#067647;--ok-bg:#ecfdf3}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--text);font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Hiragino Sans GB","Microsoft YaHei",sans-serif;line-height:1.55}
.wrap{max-width:820px;margin:0 auto;padding:28px 18px 48px}
.hero{padding:6px 2px 18px}
.hero h1{margin:0 0 6px;font-size:26px;letter-spacing:-.3px}
.hero p{margin:0;color:var(--muted);font-size:14px}
.card{background:var(--card);border:1px solid var(--line);border-radius:16px;padding:20px;margin-bottom:16px;box-shadow:0 1px 2px rgba(16,24,40,.03)}
.card h2{margin:0 0 14px;font-size:15px;font-weight:600}
.stats{display:flex;gap:10px;flex-wrap:wrap}
.stat{flex:1 1 150px;background:var(--brand-soft);border-radius:12px;padding:14px 16px}
.stat .n{font-size:24px;font-weight:650;letter-spacing:-.4px}
.stat .l{color:var(--muted);font-size:12px;margin-top:2px}
.btn{display:inline-flex;align-items:center;justify-content:center;gap:6px;border:1px solid var(--line);background:#fff;color:var(--text);border-radius:10px;padding:9px 14px;font-size:13px;font-weight:550;cursor:pointer;text-decoration:none;transition:.15s}
.btn:hover{border-color:#c9d2e3;background:#fafbff}
.btn.primary{background:var(--brand);border-color:var(--brand);color:#fff}
.btn.primary:hover{background:#1d4ed8}
.btn.small{padding:6px 10px;font-size:12px;border-radius:8px}
.actions{display:flex;gap:8px;flex-wrap:wrap;margin-top:12px}
.sub-url{margin-top:12px;background:#f8fafc;border:1px dashed var(--line);border-radius:10px;padding:10px 12px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px;color:#475569;word-break:break-all}
.muted{color:var(--muted);font-size:12px}
.list{display:flex;flex-direction:column;gap:10px}
.member{display:flex;align-items:center;gap:12px;flex-wrap:wrap;border:1px solid var(--line);border-radius:12px;padding:12px 14px}
.member .grow{flex:1 1 220px;min-width:0}
.member .name{font-weight:600;margin-bottom:2px;word-break:break-all}
.member .meta{color:var(--muted);font-size:12px}
.chip{display:inline-flex;align-items:center;border-radius:999px;padding:2px 9px;font-size:11px;font-weight:600;background:#f2f4f7;color:#475467;white-space:nowrap}
.chip.ok{background:var(--ok-bg);color:var(--ok)}
.chip.warn{background:var(--warn-bg);color:var(--warn)}
.chip.danger{background:var(--danger-bg);color:var(--danger)}
.qr{display:none;margin-top:14px;padding:16px;border:1px solid var(--line);border-radius:12px;text-align:center;background:#fcfdff}
.qr.open{display:block}
.qr img{width:220px;max-width:100%;height:auto;image-rendering:pixelated}
.qr p{margin:8px 0 0;color:var(--muted);font-size:12px}
.info{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px}
.info .item{background:#f8fafc;border-radius:10px;padding:12px 14px;min-width:0}
.info .k{color:var(--muted);font-size:12px;margin-bottom:2px}
.info .v{font-weight:600;word-break:break-all}
.lines{display:flex;flex-direction:column;gap:10px}
.line{border:1px solid var(--line);border-radius:12px;padding:12px 14px}
.line-head{display:flex;gap:8px;align-items:center;flex-wrap:wrap}
.line-head .name{font-weight:600;margin-right:auto;word-break:break-all}
.tags{display:flex;gap:6px;flex-wrap:wrap;margin-top:8px}
.tag{background:#f2f4f7;color:#475467;border-radius:6px;padding:2px 7px;font-size:11px;font-weight:600;letter-spacing:.2px}
.tabs{display:flex;gap:8px;margin-bottom:14px;background:#f2f4f7;padding:4px;border-radius:12px;width:max-content;max-width:100%}
.tabs button{border:0;background:transparent;padding:7px 16px;border-radius:9px;font-size:13px;font-weight:600;color:var(--muted);cursor:pointer}
.tabs button.active{background:#fff;color:var(--text);box-shadow:0 1px 3px rgba(16,24,40,.08)}
.apps{display:flex;flex-direction:column;gap:10px}
.app{border:1px solid var(--line);border-radius:12px;padding:12px 14px;display:flex;gap:12px;align-items:center;flex-wrap:wrap}
.app .grow{flex:1 1 240px;min-width:0}
.app .name{font-weight:600;margin-bottom:2px}
.app .hint{color:var(--muted);font-size:12px}
.app-ico{width:34px;height:34px;border-radius:10px;background:var(--brand-soft);display:inline-flex;align-items:center;justify-content:center;font-size:18px;flex:none}
details.card>summary{list-style:none;cursor:pointer;display:flex;align-items:center;justify-content:space-between;gap:12px;font-size:15px;font-weight:600}
details.card>summary::-webkit-details-marker{display:none}
details.card>summary::after{content:"展开";color:var(--brand);font-size:12px;font-weight:600}
details.card[open]>summary::after{content:"收起"}
details.card>summary+*{margin-top:14px}
.toast{position:fixed;left:50%;bottom:28px;transform:translateX(-50%) translateY(10px);background:#111827;color:#fff;padding:9px 16px;border-radius:10px;font-size:13px;opacity:0;pointer-events:none;transition:.2s;z-index:50}
.toast.show{opacity:1;transform:translateX(-50%) translateY(0)}
.foot{color:var(--muted);font-size:11px;text-align:center;margin-top:22px;line-height:1.7}
@media(max-width:640px){.info{grid-template-columns:1fr}.wrap{padding:18px 14px 40px}.hero h1{font-size:22px}.card{padding:16px}.member .actions{width:100%}}
`

const viewJS = `
(function(){
  function toast(text){
    var el=document.getElementById('toast');
    if(!el){el=document.createElement('div');el.id='toast';el.className='toast';document.body.appendChild(el);}
    el.textContent=text;el.classList.add('show');
    clearTimeout(el._t);el._t=setTimeout(function(){el.classList.remove('show')},1800);
  }
  function fallbackCopy(text){
    var ta=document.createElement('textarea');ta.value=text;ta.setAttribute('readonly','');
    ta.style.position='fixed';ta.style.top='-1000px';document.body.appendChild(ta);
    ta.select();ta.setSelectionRange(0,ta.value.length);
    var ok=false;try{ok=document.execCommand('copy')}catch(e){ok=false}
    document.body.removeChild(ta);return ok;
  }
  function copy(text){
    if(navigator.clipboard && window.isSecureContext){
      navigator.clipboard.writeText(text).then(function(){toast('已复制')},function(){fallbackCopy(text)?toast('已复制'):toast('复制失败，请手动选择')});
    } else {
      fallbackCopy(text)?toast('已复制'):toast('复制失败，请手动选择');
    }
  }
  document.addEventListener('click',function(event){
    var copyBtn=event.target.closest('[data-copy]');
    if(copyBtn){event.preventDefault();copy(copyBtn.getAttribute('data-copy')||'');return;}
    var qrBtn=event.target.closest('[data-qr]');
    if(qrBtn){event.preventDefault();var target=document.getElementById(qrBtn.getAttribute('data-qr'));if(target){target.classList.toggle('open');}return;}
    var tab=event.target.closest('[data-tab]');
    if(tab){event.preventDefault();var name=tab.getAttribute('data-tab');
      document.querySelectorAll('[data-tab]').forEach(function(b){b.classList.toggle('active',b===tab)});
      document.querySelectorAll('[data-panel]').forEach(function(p){p.style.display=p.getAttribute('data-panel')===name?'block':'none'});
      return;}
    var jump=event.target.closest('[data-scroll]');
    if(jump){event.preventDefault();var el=document.getElementById(jump.getAttribute('data-scroll'));if(el){el.scrollIntoView({behavior:'smooth',block:'start'});}}
  });
})();
`

const groupViewHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow">
<title>{{.GroupName}} · 订阅中心</title>
<style>` + viewCSS + `</style>
</head>
<body>
<div class="wrap">
  <div class="hero">
    <h1>订阅中心</h1>
    <p>{{.GroupName}} · 这里可以复制订阅、查看二维码或导入代理软件。</p>
  </div>

  <div class="card">
    <h2>客户概览</h2>
    <div class="stats">
      <div class="stat"><div class="n">{{.ClientCount}}</div><div class="l">可用客户端</div></div>
      <div class="stat"><div class="n">{{.LineCount}}</div><div class="l">可交付线路</div></div>
    </div>
    <div class="muted" style="margin-top:12px">{{.ClientCount}} 个客户端 · {{.LineCount}} 条线路</div>
  </div>

  <div class="card">
    <h2>整组订阅</h2>
    <div class="muted">订阅包含本组全部可交付线路，更新后客户端会自动同步。</div>
    <div class="sub-url">{{.GroupSubURL}}</div>
    <div class="actions">
      <button class="btn primary" type="button" data-copy="{{.GroupSubURL}}">复制整组订阅地址</button>
      <button class="btn" type="button" data-qr="qr-group">订阅二维码</button>
      <button class="btn" type="button" data-scroll="apps">导入到客户端</button>
    </div>
    <div class="qr" id="qr-group">
      <img src="{{.GroupQR}}" alt="整组订阅二维码">
      <p>扫码后得到上方整组订阅地址</p>
    </div>
  </div>

  <div class="card">
    <h2>我的客户端</h2>
    {{if .Members}}
    <div class="list">
      {{range .Members}}
      <div class="member">
        <div class="grow">
          <div class="name">{{.Name}}</div>
          <div class="meta">到期 <span class="chip {{.ExpiryKind}}">{{.ExpiryText}}</span> · 上次在线 {{.OnlineText}}</div>
        </div>
        <div class="actions" style="margin-top:0">
          <a class="btn small" href="{{.ViewURL}}">查看详情</a>
          <button class="btn small" type="button" data-copy="{{.SubURL}}">复制个人订阅地址</button>
        </div>
      </div>
      {{end}}
    </div>
    {{else}}
    <div class="muted">该订阅组暂无可用客户端。</div>
    {{end}}
  </div>

  <details class="card" id="apps">
    <summary>导入整组订阅</summary>
    <div class="tabs">
      <button type="button" data-tab="ios" class="active">iOS 苹果</button>
      <button type="button" data-tab="android">安卓 Android</button>
    </div>
    <div data-panel="ios">
      <div class="apps">
        {{range .IOS}}
        <div class="app">
          <span class="app-ico" aria-hidden="true">{{.Icon}}</span>
          <div class="grow"><div class="name">{{.Name}}</div><div class="hint">{{.Hint}}</div></div>
          <button class="btn small" type="button" data-copy="{{$.GroupSubURL}}">复制订阅地址</button>
          {{if .HasLink}}<a class="btn small primary" href="{{.Import}}">一键导入</a>{{end}}
        </div>
        {{end}}
      </div>
    </div>
    <div data-panel="android" style="display:none">
      <div class="apps">
        {{range .Android}}
        <div class="app">
          <span class="app-ico" aria-hidden="true">{{.Icon}}</span>
          <div class="grow"><div class="name">{{.Name}}</div><div class="hint">{{.Hint}}</div></div>
          <button class="btn small" type="button" data-copy="{{$.GroupSubURL}}">复制订阅地址</button>
          {{if .HasLink}}<a class="btn small primary" href="{{.Import}}">一键导入</a>{{end}}
        </div>
        {{end}}
      </div>
    </div>
  </details>

  <div class="foot">此页面由订阅配置生成，仅包含交付所需信息。<br>请勿把链接转发给他人。</div>
</div>
<script>` + viewJS + `</script>
</body>
</html>`

const clientViewHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow">
<title>{{.ClientName}} · 我的订阅</title>
<style>` + viewCSS + `</style>
</head>
<body>
<div class="wrap">
  <div class="hero">
    <h1>{{.ClientName}}</h1>
    <p>我的订阅 · 复制订阅或单条配置，也可以导入代理软件。</p>
  </div>

  <div class="card">
    <h2>订阅信息</h2>
    <div class="info">
      <div class="item"><div class="k">到期时间</div><div class="v"><span class="chip {{.ExpiryKind}}">{{.ExpiryText}}</span></div></div>
      <div class="item"><div class="k">上次在线</div><div class="v">{{.OnlineText}}</div></div>
    </div>
  </div>

  <div class="card">
    <h2>个人订阅</h2>
    <div class="muted">这个地址会随配置更新，请使用「复制个人订阅地址」。</div>
    <div class="sub-url">{{.SubURL}}</div>
    <div class="actions">
      <button class="btn primary" type="button" data-copy="{{.SubURL}}">复制个人订阅地址</button>
      <button class="btn" type="button" data-qr="qr-sub">订阅二维码</button>
    </div>
    <div class="qr" id="qr-sub">
      <img src="{{.SubQR}}" alt="个人订阅二维码">
      <p>扫码后得到上方个人订阅地址</p>
    </div>
  </div>

  <div class="card">
    <h2>线路配置</h2>
    <div class="muted">共 {{len .Lines}} 条可交付线路；「复制全部」得到当前分享链接，每行一条。</div>
    <div class="actions">
      <button class="btn" type="button" data-copy="{{.LinesText}}">复制全部线路配置</button>
    </div>
    {{if .Lines}}
    <div class="lines" style="margin-top:12px">
      {{range $index, $line := .Lines}}
      <div class="line">
        <div class="line-head">
          <div class="name">{{$line.Name}}</div>
          <button class="btn small" type="button" data-copy="{{$line.URL}}">复制本条配置</button>
          <button class="btn small" type="button" data-qr="qr-line-{{$index}}">二维码</button>
        </div>
        <div class="tags">
          <span class="tag">{{$line.Protocol}}</span>
          <span class="tag">{{$line.Transport}}</span>
          <span class="tag">{{$line.Security}}</span>
        </div>
        <div class="qr" id="qr-line-{{$index}}">
          <img src="{{$line.QR}}" alt="线路二维码">
          <p>{{$line.Name}} 的分享链接</p>
        </div>
      </div>
      {{end}}
    </div>
    {{else}}
    <div class="muted" style="margin-top:12px">暂无可用线路。</div>
    {{end}}
  </div>

  <div class="card" id="apps">
    <h2>导入当前成员订阅</h2>
    <div class="tabs">
      <button type="button" data-tab="ios" class="active">iOS 苹果</button>
      <button type="button" data-tab="android">安卓 Android</button>
    </div>
    <div data-panel="ios">
      <div class="apps">
        {{range .IOS}}
        <div class="app">
          <span class="app-ico" aria-hidden="true">{{.Icon}}</span>
          <div class="grow"><div class="name">{{.Name}}</div><div class="hint">{{.Hint}}</div></div>
          <button class="btn small" type="button" data-copy="{{$.SubURL}}">复制订阅地址</button>
          {{if .HasLink}}<a class="btn small primary" href="{{.Import}}">一键导入</a>{{end}}
        </div>
        {{end}}
      </div>
    </div>
    <div data-panel="android" style="display:none">
      <div class="apps">
        {{range .Android}}
        <div class="app">
          <span class="app-ico" aria-hidden="true">{{.Icon}}</span>
          <div class="grow"><div class="name">{{.Name}}</div><div class="hint">{{.Hint}}</div></div>
          <button class="btn small" type="button" data-copy="{{$.SubURL}}">复制订阅地址</button>
          {{if .HasLink}}<a class="btn small primary" href="{{.Import}}">一键导入</a>{{end}}
        </div>
        {{end}}
      </div>
    </div>
  </div>

  <div class="foot">此页面由订阅配置生成，仅包含交付所需信息。<br>请勿把链接转发给他人。</div>
</div>
<script>` + viewJS + `</script>
</body>
</html>`

var groupViewTemplate = template.Must(template.New("group").Parse(groupViewHTML))
var clientViewTemplate = template.Must(template.New("client").Parse(clientViewHTML))
