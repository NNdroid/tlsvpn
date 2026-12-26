/* 客户端 ECMP 源端口拨号设置 UI。JSON 编辑器保持唯一事实来源：
   读写 client.ecmp（仅 client 模式显示；server 模式自动隐藏）。 */
(function(){
  'use strict';

  const pane=document.getElementById('pane-settings');
  const editor=document.getElementById('cfg-editor');
  if(!pane||!editor)return;

  const COPY={
    'zh-CN':{
      title:'ECMP 源端口拨号（客户端）',
      sub:'类似 ECMPilot 通过 TCP 源端口哈希优选低延迟路径，无需 nftables/NAT，也不改协议。SOCKS5 开启时自动旁路。',
      enabled:'启用 ECMP 源端口拨号',
      mode:'拨号模式',
      modes:{hybrid:'hybrid（推荐：池优先 + 冷启动竞速）',race:'race（每次建连并发竞速）',pool:'pool（后台补池 + 取优）'},
      portMin:'源端口下限',portMax:'源端口上限',
      raceCount:'竞速并发数',poolSize:'优质池容量',
      probeTimeout:'探测超时 (ms)',probeInterval:'探测间隔 (ms)',
      maxConc:'后台探测并发上限',cooldown:'端口冷却时间 (s)',
      qualityTTL:'质量有效期 (min)',minGain:'最小优势阈值 (µs)',
      autoRedial:'启用劣化连接自动重拨换端口',
      autoRedialHint:'仅在单条连接持续劣化并超过阈值与保持时长后，单槽位平滑重拨换端口（不影响其他健康连接）。',
      ratio:'劣化倍率阈值',excess:'最小额外延迟 (ms)',
      hold:'持续保持时长 (s)',redialCooldown:'全局重拨冷却 (s)',
    },
    'zh-TW':{
      title:'ECMP 來源連接埠撥號（用戶端）',
      sub:'類似 ECMPilot 透過 TCP 來源連接埠雜湊優選低延遲路徑，無需 nftables/NAT，也不改協定。SOCKS5 開啟時自動旁路。',
      enabled:'啟用 ECMP 來源連接埠撥號',
      mode:'撥號模式',
      modes:{hybrid:'hybrid（推薦：池優先 + 冷啟動競速）',race:'race（每次連線並發競速）',pool:'pool（背景補池 + 取優）'},
      portMin:'來源連接埠下限',portMax:'來源連接埠上限',
      raceCount:'競速並發數',poolSize:'優質池容量',
      probeTimeout:'探測逾時 (ms)',probeInterval:'探測間隔 (ms)',
      maxConc:'背景探測並發上限',cooldown:'連接埠冷卻時間 (s)',
      qualityTTL:'品質有效期 (min)',minGain:'最小優勢閾值 (µs)',
      autoRedial:'啟用劣化連線自動重撥換連接埠',
      autoRedialHint:'僅在單條連線持續劣化並超過閾值與保持時長後，單槽位平滑重撥換連接埠（不影響其他健康連線）。',
      ratio:'劣化倍率閾值',excess:'最小額外延遲 (ms)',
      hold:'持續保持時長 (s)',redialCooldown:'全域重撥冷卻 (s)',
    },
    en:{
      title:'ECMP source-port dialing (client)',
      sub:'ECMPilot-style TCP source-port selection for lower-latency ECMP paths. No nftables/NAT or wire changes. Auto-bypassed when SOCKS5 is enabled.',
      enabled:'Enable ECMP source-port dialing',
      mode:'Dial mode',
      modes:{hybrid:'hybrid (recommended: pool-first + cold-start race)',race:'race (concurrent dial on connect)',pool:'pool (background probe pool)'},
      portMin:'Source port min',portMax:'Source port max',
      raceCount:'Race concurrency',poolSize:'Pool size',
      probeTimeout:'Probe timeout (ms)',probeInterval:'Probe interval (ms)',
      maxConc:'Max probe concurrency',cooldown:'Port cooldown (s)',
      qualityTTL:'Quality TTL (min)',minGain:'Min gain margin (µs)',
      autoRedial:'Auto-redial persistently degraded connections',
      autoRedialHint:'Recycles at most one persistently degraded connection onto a new source port after hold duration and global cooldown.',
      ratio:'Degradation ratio',excess:'Min excess delay (ms)',
      hold:'Hold duration (s)',redialCooldown:'Global cooldown (s)',
    },
    de:{
      title:'ECMP-Quellport-Einwahl (Client)',
      sub:'ECMPilot-ähnliche Auswahl von TCP-Quellports für latenzärmere ECMP-Pfade. Ohne nftables/NAT oder Protokolländerung. Bei SOCKS5 automatisch umgangen.',
      enabled:'ECMP-Quellport-Einwahl aktivieren',
      mode:'Einwahlmodus',
      modes:{hybrid:'hybrid (empfohlen: Pool + Kaltstart-Race)',race:'race (paralleler Verbindungsaufbau)',pool:'pool (Hintergrund-Probe-Pool)'},
      portMin:'Quellport min',portMax:'Quellport max',
      raceCount:'Race-Parallelität',poolSize:'Pool-Größe',
      probeTimeout:'Probe-Timeout (ms)',probeInterval:'Probe-Intervall (ms)',
      maxConc:'Max. Probe-Parallelität',cooldown:'Port-Abkühlung (s)',
      qualityTTL:'Qualitäts-TTL (min)',minGain:'Mindestgewinn (µs)',
      autoRedial:'Degradierte Verbindungen automatisch neu aufbauen',
      autoRedialHint:'Baut höchstens eine dauerhaft degradierte Verbindung nach Haltedauer und globaler Abkühlzeit auf einem neuen Quellport neu auf.',
      ratio:'Degradierungsfaktor',excess:'Min. Zusatzlatenz (ms)',
      hold:'Haltedauer (s)',redialCooldown:'Globale Abkühlzeit (s)',
    },
    fr:{
      title:'Numérotation port source ECMP (client)',
      sub:'Sélection de ports sources TCP façon ECMPilot pour des chemins ECMP plus rapides. Sans nftables/NAT ni changement de protocole. Contourné si SOCKS5 est actif.',
      enabled:'Activer la sélection de port source ECMP',
      mode:'Mode de connexion',
      modes:{hybrid:'hybrid (recommandé : pool + course au démarrage)',race:'race (course parallèle à la connexion)',pool:'pool (sonde en arrière-plan)'},
      portMin:'Port source min',portMax:'Port source max',
      raceCount:'Concurrence de course',poolSize:'Taille du pool',
      probeTimeout:'Timeout sonde (ms)',probeInterval:'Intervalle sonde (ms)',
      maxConc:'Concurrence max des sondes',cooldown:'Refroidissement port (s)',
      qualityTTL:'TTL qualité (min)',minGain:'Gain minimal (µs)',
      autoRedial:'Rappeler automatiquement les connexions dégradées',
      autoRedialHint:'Recycle au plus une connexion durablement dégradée vers un nouveau port source après maintien et délai global.',
      ratio:'Ratio de dégradation',excess:'Surplus minimal (ms)',
      hold:'Durée de maintien (s)',redialCooldown:'Délai global (s)',
    },
    ja:{
      title:'ECMP 送信元ポートダイヤル（クライアント）',
      sub:'ECMPilot 風の TCP 送信元ポート選択で低遅延 ECMP 経路を利用。nftables/NAT やプロトコル変更不要。SOCKS5 有効時は自動バイパス。',
      enabled:'ECMP 送信元ポートダイヤルを有効化',
      mode:'ダイヤルモード',
      modes:{hybrid:'hybrid（推奨：プール優先 + コールドスタート競合）',race:'race（接続時に並列競合）',pool:'pool（バックグラウンド補完）'},
      portMin:'送信元ポート下限',portMax:'送信元ポート上限',
      raceCount:'競合並列数',poolSize:'プールサイズ',
      probeTimeout:'プローブタイムアウト (ms)',probeInterval:'プローブ間隔 (ms)',
      maxConc:'最大プローブ並列数',cooldown:'ポート冷却時間 (s)',
      qualityTTL:'品質有効期限 (min)',minGain:'最小改善幅 (µs)',
      autoRedial:'劣化接続の自動再ダイヤルを有効化',
      autoRedialHint:'保持時間とグローバル冷却後、持続的に劣化した接続を最大 1 本だけ別ポートへ再ダイヤルします。',
      ratio:'劣化倍率',excess:'最小超過遅延 (ms)',
      hold:'保持時間 (s)',redialCooldown:'グローバル冷却 (s)',
    },
  };

  const root=document.createElement('div');
  root.className='rts-box';
  root.id='ecmp-settings-box';
  root.innerHTML=`
    <div class="rts-head"><div><h3 data-ecmp-t="title"></h3><p data-ecmp-t="sub"></p></div></div>
    <div class="rts-grid">
      <div class="rts-field wide">
        <label style="display:flex;align-items:center;gap:8px;cursor:pointer">
          <input id="ecmp-enabled" type="checkbox" style="width:auto">
          <span data-ecmp-t="enabled"></span>
        </label>
      </div>
      <div class="rts-field wide" data-ecmp-opt>
        <label data-ecmp-t="mode"></label>
        <select id="ecmp-mode"><option value="hybrid"></option><option value="race"></option><option value="pool"></option></select>
      </div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="portMin"></label><input id="ecmp-port-min" type="number" min="1024" max="65535" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="portMax"></label><input id="ecmp-port-max" type="number" min="1024" max="65535" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="raceCount"></label><input id="ecmp-race-count" type="number" min="1" max="16" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="poolSize"></label><input id="ecmp-pool-size" type="number" min="1" max="256" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="probeTimeout"></label><input id="ecmp-probe-timeout" type="number" min="50" max="10000" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="probeInterval"></label><input id="ecmp-probe-interval" type="number" min="50" max="60000" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="maxConc"></label><input id="ecmp-max-conc" type="number" min="1" max="8" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="cooldown"></label><input id="ecmp-cooldown" type="number" min="1" max="3600" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="qualityTTL"></label><input id="ecmp-quality-ttl" type="number" min="1" max="1440" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-opt><label data-ecmp-t="minGain"></label><input id="ecmp-min-gain" type="number" min="0" max="5000000" step="1" inputmode="numeric"></div>
      <div class="rts-field wide" data-ecmp-opt>
        <label style="display:flex;align-items:center;gap:8px;cursor:pointer">
          <input id="ecmp-auto-redial" type="checkbox" style="width:auto">
          <span data-ecmp-t="autoRedial"></span>
        </label>
        <div class="rts-help" data-ecmp-t="autoRedialHint"></div>
      </div>
      <div class="rts-field" data-ecmp-redial><label data-ecmp-t="ratio"></label><input id="ecmp-redial-ratio" type="number" min="1.05" max="20" step="0.05"></div>
      <div class="rts-field" data-ecmp-redial><label data-ecmp-t="excess"></label><input id="ecmp-redial-excess" type="number" min="1" max="5000" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-redial><label data-ecmp-t="hold"></label><input id="ecmp-redial-hold" type="number" min="5" max="3600" step="1" inputmode="numeric"></div>
      <div class="rts-field" data-ecmp-redial><label data-ecmp-t="redialCooldown"></label><input id="ecmp-redial-cooldown" type="number" min="10" max="86400" step="1" inputmode="numeric"></div>
    </div>`;
  editor.parentNode.insertBefore(root,editor);

  const q=id=>document.getElementById(id);
  const el={
    enabled:q('ecmp-enabled'),mode:q('ecmp-mode'),
    portMin:q('ecmp-port-min'),portMax:q('ecmp-port-max'),
    raceCount:q('ecmp-race-count'),poolSize:q('ecmp-pool-size'),
    probeTimeout:q('ecmp-probe-timeout'),probeInterval:q('ecmp-probe-interval'),
    maxConc:q('ecmp-max-conc'),cooldown:q('ecmp-cooldown'),
    qualityTTL:q('ecmp-quality-ttl'),minGain:q('ecmp-min-gain'),
    autoRedial:q('ecmp-auto-redial'),
    ratio:q('ecmp-redial-ratio'),excess:q('ecmp-redial-excess'),
    hold:q('ecmp-redial-hold'),redialCooldown:q('ecmp-redial-cooldown'),
  };
  const DEFAULTS={
    enabled:false,mode:'hybrid',
    port_min:32768,port_max:60999,
    race_count:4,pool_size:16,
    probe_timeout_ms:500,probe_interval_ms:250,
    max_concurrency:2,cooldown_sec:125,
    quality_ttl_min:60,min_gain_us:0,
    auto_redial:false,auto_redial_ratio:1.5,
    auto_redial_min_excess_ms:5,auto_redial_hold_sec:30,
    auto_redial_cooldown_sec:180,
  };

  function lang(){const l=document.documentElement.lang||'en';return COPY[l]||COPY.en;}
  function translate(){
    const c=lang();
    root.querySelectorAll('[data-ecmp-t]').forEach(n=>{const k=n.dataset.ecmpT;if(c[k]!=null)n.textContent=c[k];});
    Array.from(el.mode.options).forEach(o=>{o.textContent=c.modes[o.value]||o.value;});
  }
  function parseEditor(){try{return JSON.parse(editor.value||'{}');}catch(_){return null;}}
  function optionValue(sel,v){
    if(v===undefined||v===null)return false;
    v=String(v);
    return Array.from(sel.options).some(o=>o.value===v);
  }
  function updateVisibility(isClient){
    root.style.display=isClient?'':'none';
    const on=!!el.enabled.checked;
    root.querySelectorAll('[data-ecmp-opt]').forEach(n=>{n.style.display=on?'':'none';});
    const rOn=on&&!!el.autoRedial.checked;
    root.querySelectorAll('[data-ecmp-redial]').forEach(n=>{n.style.display=rOn?'':'none';});
  }
  function valOr(obj,key){return obj&&obj[key]!=null?String(obj[key]):String(DEFAULTS[key]);}
  let formDirty=false;
  function fromEditor(){
    const cfg=parseEditor();if(!cfg)return false;
    formDirty=false;
    const isClient=cfg.mode==='client';
    const e=(cfg.client&&cfg.client.ecmp)||null;
    el.enabled.checked=!!(e&&e.enabled);
    el.mode.value=(e&&e.mode&&optionValue(el.mode,e.mode))?String(e.mode):DEFAULTS.mode;
    el.portMin.value=valOr(e,'port_min');
    el.portMax.value=valOr(e,'port_max');
    el.raceCount.value=valOr(e,'race_count');
    el.poolSize.value=valOr(e,'pool_size');
    el.probeTimeout.value=valOr(e,'probe_timeout_ms');
    el.probeInterval.value=valOr(e,'probe_interval_ms');
    el.maxConc.value=valOr(e,'max_concurrency');
    el.cooldown.value=valOr(e,'cooldown_sec');
    el.qualityTTL.value=valOr(e,'quality_ttl_min');
    el.minGain.value=valOr(e,'min_gain_us');
    el.autoRedial.checked=!!(e&&e.auto_redial);
    el.ratio.value=valOr(e,'auto_redial_ratio');
    el.excess.value=valOr(e,'auto_redial_min_excess_ms');
    el.hold.value=valOr(e,'auto_redial_hold_sec');
    el.redialCooldown.value=valOr(e,'auto_redial_cooldown_sec');
    updateVisibility(isClient);
    return true;
  }
  function readInt(node,fallback){const v=parseInt(node.value,10);return Number.isFinite(v)?v:fallback;}
  function readFloat(node,fallback){const v=parseFloat(node.value);return Number.isFinite(v)?v:fallback;}
  function toEditor(syncDom){
    const cfg=parseEditor();if(!cfg||cfg.mode!=='client')return false;
    cfg.client=cfg.client||{};
    if(!syncDom){
      if(!cfg.client.ecmp)return true;
      return true;
    }
    cfg.client.ecmp={
      enabled:!!el.enabled.checked,
      mode:el.mode.value||DEFAULTS.mode,
      port_min:readInt(el.portMin,DEFAULTS.port_min),
      port_max:readInt(el.portMax,DEFAULTS.port_max),
      race_count:readInt(el.raceCount,DEFAULTS.race_count),
      pool_size:readInt(el.poolSize,DEFAULTS.pool_size),
      probe_timeout_ms:readInt(el.probeTimeout,DEFAULTS.probe_timeout_ms),
      probe_interval_ms:readInt(el.probeInterval,DEFAULTS.probe_interval_ms),
      max_concurrency:readInt(el.maxConc,DEFAULTS.max_concurrency),
      cooldown_sec:readInt(el.cooldown,DEFAULTS.cooldown_sec),
      quality_ttl_min:readInt(el.qualityTTL,DEFAULTS.quality_ttl_min),
      min_gain_us:readInt(el.minGain,DEFAULTS.min_gain_us),
      auto_redial:!!el.autoRedial.checked,
      auto_redial_ratio:readFloat(el.ratio,DEFAULTS.auto_redial_ratio),
      auto_redial_min_excess_ms:readInt(el.excess,DEFAULTS.auto_redial_min_excess_ms),
      auto_redial_hold_sec:readInt(el.hold,DEFAULTS.auto_redial_hold_sec),
      auto_redial_cooldown_sec:readInt(el.redialCooldown,DEFAULTS.auto_redial_cooldown_sec),
    };
    editor.value=JSON.stringify(cfg,null,2);
    if(syncDom)formDirty=false;
    return true;
  }

  root.addEventListener('input',()=>{formDirty=true;});
  root.addEventListener('change',ev=>{
    if(ev.target===el.enabled||ev.target===el.autoRedial)updateVisibility(true);
    toEditor(true);
  });
  translate();fromEditor();
  editor.addEventListener('input',fromEditor);

  const originalLoad=window.loadConfig;
  if(typeof originalLoad==='function')window.loadConfig=async function(){const r=await originalLoad.apply(this,arguments);fromEditor();return r;};
  const originalSave=window.saveConfig;
  if(typeof originalSave==='function')window.saveConfig=async function(){toEditor(formDirty);const r=await originalSave.apply(this,arguments);setTimeout(fromEditor,0);return r;};

  let lastEditorValue=editor.value;
  setInterval(function(){if(editor.value!==lastEditorValue){lastEditorValue=editor.value;fromEditor();}},400);
})();
