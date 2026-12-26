(() => {
  'use strict';
  const root=document.getElementById('pane-status');
  if(!root||document.getElementById('frameviz-card'))return;

  // Frame visualizer-specific strings. Keep protocol field names and cipher names
  // unchanged, but route every human-readable label and explanation through i18n.
  const FRAMEVIZ_DETAIL_I18N={
    'zh-CN':{
      kpi_header:'协议头 (header)',kpi_data_len:'数据长度 (dataLen)',kpi_pad_len:'填充长度 (padLen)',kpi_batch:'聚合批次 (batch)',
      tail_n:'尾帧 N',soft:'软上限',ethernet_frame:'1514 B Ethernet 帧',aead_tag:'16 B AEAD 认证标签',inner_aead:'内层 AEAD',
      header_desc:'固定 10 B 大端序头。示例：dataLen=1514+16=1530，普通数据帧 padLen=0，seq=42。dataLen 包含 AEAD 认证标签，不包含填充字节；seq=0 为明文控制面。',
      aead_desc:'AES-256-GCM · AES-128-GCM · ChaCha20-Poly1305 · XChaCha20-Poly1305。AAD = dataLen（4 B BE）|| padLen（2 B BE）|| seq（4 B BE），共 10 B（v4 起绑定 padLen 防篡改）。当前所有算法均使用 16 B 认证标签。',
      tail_desc:'数据帧先按 padLen=0 聚合。可选的 MSS 对齐填充（仅当 ≤ 有效批次字节的 10% 且 ≤ 512 B）在 Go 中于统一加密前写入尾帧 padLen，在 Rust 中作为独立的空 seq=0 覆盖帧（dataLen=0、padLen=N）追加，两端线路完全互通且不破坏 AAD。',
      detail_desc:'伪装填充字节从进程内 1 MiB 随机池复制。密钥由带随机 8 B salt 的 HKDF-SHA256 派生；AES-GCM / ChaCha20 nonce = seq(4BE) || salt(8B)；XChaCha20 nonce = SHA-256("tlsvpn-xchacha20-nonce-v1" || salt)[0:20] || seq(4BE)。',
      batch_limits:'{batch} · 软上限 12 KiB · TLS 明文最大 16 KiB',frame:'帧 #{n} · padLen=0',final_frame:'最后一帧 · padLen=N',
      flow:'Ethernet → 10 B TLSVPN 头 → 聚合（Go 先定尾帧 padLen 再 AEAD 封包；Rust 封包后可选追加空 seq=0 覆盖帧）→ TLS 写入',
      control_note:'协议 v7 的 seq=0 帧绕过内层 AEAD（外层仍有 TLS）。独立控制帧按 pad_mode 使用 bucket/off 填充。类型：空载荷=心跳/覆盖帧 · 0x01=FEC parity · 0x02=FEC mode（16 B）· 0x07=active-paths 位图（3 B）· 0x08/0x09=单调时钟测量探针/回复（38 B，含 epoch/seq/reply_on/3×u64 ns）· 0x0A/0x0B=可选协商的 abs_owd 墙钟校准探针/回复（42 B，与 0x08/0x09 共享 epoch/seq 前缀，flags bit0 标示对端未同步，clock_sync 开启且双方同意时启用）。未知、畸形或未协商控制帧一律 fail-closed 断链。',
    },
    'zh-TW':{
      kpi_header:'協定標頭 (header)',kpi_data_len:'資料長度 (dataLen)',kpi_pad_len:'填充長度 (padLen)',kpi_batch:'聚合批次 (batch)',
      tail_n:'尾幀 N',soft:'軟上限',ethernet_frame:'1514 B Ethernet 訊框',aead_tag:'16 B AEAD 驗證標籤',inner_aead:'內層 AEAD',
      header_desc:'固定 10 B 大端序標頭。範例：dataLen=1514+16=1530，一般資料幀 padLen=0，seq=42。dataLen 包含 AEAD 驗證標籤，不包含填充位元組；seq=0 為明文控制面。',
      aead_desc:'AES-256-GCM · AES-128-GCM · ChaCha20-Poly1305 · XChaCha20-Poly1305。AAD = dataLen（4 B BE）|| padLen（2 B BE）|| seq（4 B BE），共 10 B（v4 起綁定 padLen 防竄改）。目前所有演算法都使用 16 B 驗證標籤。',
      tail_desc:'資料幀先以 padLen=0 聚合。可選的 MSS 對齊填充（僅當 ≤ 有效批次位元組的 10% 且 ≤ 512 B）在 Go 中於統一加密前寫入尾幀 padLen，在 Rust 中作為獨立的空 seq=0 覆蓋幀（dataLen=0、padLen=N）附加，兩端線路完全互通且不破壞 AAD。',
      detail_desc:'偽裝填充位元組從程序內 1 MiB 隨機池複製。金鑰由帶隨機 8 B salt 的 HKDF-SHA256 衍生；AES-GCM / ChaCha20 nonce = seq(4BE) || salt(8B)；XChaCha20 nonce = SHA-256("tlsvpn-xchacha20-nonce-v1" || salt)[0:20] || seq(4BE)。',
      batch_limits:'{batch} · 軟上限 12 KiB · TLS 明文最大 16 KiB',frame:'訊框 #{n} · padLen=0',final_frame:'最後一幀 · padLen=N',
      flow:'Ethernet → 10 B TLSVPN 標頭 → 聚合（Go 先定尾幀 padLen 再 AEAD 封裝；Rust 封裝後可選附加空 seq=0 覆蓋幀）→ TLS 寫入',
      control_note:'協定 v7 的 seq=0 訊框略過內層 AEAD（外層仍有 TLS）。獨立控制訊框依 pad_mode 使用 bucket/off 填充。類型：空載荷=心跳/覆蓋幀 · 0x01=FEC parity · 0x02=FEC mode（16 B）· 0x07=active-paths 位圖（3 B）· 0x08/0x09=單調時鐘測量探針/回覆（38 B，含 epoch/seq/reply_on/3×u64 ns）· 0x0A/0x0B=可選協商的 abs_owd 牆鐘校準探針/回覆（42 B，與 0x08/0x09 共享 epoch/seq 前綴，flags bit0 標示對端未同步，clock_sync 開啟且雙方同意時啟用）。未知、畸形或未協商控制幀一律 fail-closed 斷線。',
    },
    en:{
      kpi_header:'Protocol header',kpi_data_len:'Data length (dataLen)',kpi_pad_len:'Padding length (padLen)',kpi_batch:'Aggregate batch',
      tail_n:'tail N',soft:'soft limit',ethernet_frame:'1514 B Ethernet frame',aead_tag:'16 B AEAD authentication tag',inner_aead:'Inner AEAD',
      header_desc:'Fixed 10 B big-endian header. Example: dataLen=1514+16=1530, ordinary data frame padLen=0, seq=42. dataLen includes the AEAD tag and excludes padding; seq=0 carries the plaintext control plane.',
      aead_desc:'AES-256-GCM · AES-128-GCM · ChaCha20-Poly1305 · XChaCha20-Poly1305. AAD = dataLen (4 B BE) || padLen (2 B BE) || seq (4 B BE), 10 B total (padLen bound since v4). Every current algorithm uses a 16 B authentication tag.',
      tail_desc:'Data frames are aggregated first with padLen=0. Optional MSS-alignment cover bytes (≤ 10% of useful batch bytes and ≤ 512 B) are attached to the final frame before sealing in Go, or appended as a dedicated empty seq=0 cover frame (dataLen=0, padLen=N) in Rust. Both stay wire-compatible without invalidating AAD.',
      detail_desc:'Cover bytes are copied from the process 1 MiB random pool. Keys are derived via HKDF-SHA256 with a random 8 B salt; AES-GCM / ChaCha20 nonce = seq(4BE) || salt(8B); XChaCha20 nonce = SHA-256("tlsvpn-xchacha20-nonce-v1" || salt)[0:20] || seq(4BE).',
      batch_limits:'{batch} · soft limit 12 KiB · maximum TLS plaintext 16 KiB',frame:'Frame #{n} · padLen=0',final_frame:'Final frame · padLen=N',
      flow:'Ethernet → 10 B TLSVPN header → aggregate (Go: tail padLen then seal; Rust: seal then optional empty seq=0 cover frame) → TLS Write',
      control_note:'Protocol v7 seq=0 frames bypass inner AEAD (still protected by outer TLS). Standalone control frames may use bucket/off padding selected by pad_mode. Kinds: empty=keepalive/cover · 0x01=FEC parity · 0x02=FEC mode (16 B) · 0x07=active-paths bitmap (3 B) · 0x08/0x09=monotonic measurement probe/reply (38 B: epoch/seq/reply_on/3×u64 ns) · 0x0A/0x0B=optional negotiated abs_owd wall-clock probe/reply (42 B, sharing the epoch/seq prefix with 0x08/0x09; flags bit0 marks peer unsynced; requires clock_sync on both peers). Unknown, malformed, or unnegotiated control frames fail closed.',
    },
    de:{
      kpi_header:'Protokoll-Header',kpi_data_len:'Datenlänge (dataLen)',kpi_pad_len:'Padding-Länge (padLen)',kpi_batch:'Aggregierter Batch',
      tail_n:'Tail N',soft:'weiches Limit',ethernet_frame:'1514-B-Ethernet-Frame',aead_tag:'16-B-AEAD-Authentifizierungs-Tag',inner_aead:'Innere AEAD',
      header_desc:'Fester 10-B-Big-Endian-Header. Beispiel: dataLen=1514+16=1530, bei einem normalen Datenframe ist padLen=0 und seq=42. dataLen enthält den AEAD-Tag, aber keine Padding-Bytes; seq=0 trägt die Klartext-Steuerebene.',
      aead_desc:'AES-256-GCM · AES-128-GCM · ChaCha20-Poly1305 · XChaCha20-Poly1305. AAD = dataLen (4 B BE) || padLen (2 B BE) || seq (4 B BE), gesamt 10 B (padLen seit v4 gebunden). Alle aktuellen Algorithmen verwenden einen 16-B-Authentifizierungs-Tag.',
      tail_desc:'Datenframes werden zuerst mit padLen=0 aggregiert. Optionales MSS-ausgerichtetes Tarn-Padding (≤ 10 % der Nutzbytes und ≤ 512 B) wird in Go vor dem Versiegeln an den letzten Frame angehängt oder in Rust als eigener leerer seq=0-Cover-Frame (dataLen=0, padLen=N) ergänzt. Beide sind drahtkompatibel und erhalten die AAD.',
      detail_desc:'Tarnbytes werden aus dem prozessinternen 1-MiB-Zufallspool kopiert. Schlüssel stammen aus HKDF-SHA256 mit zufälligem 8-B-Salt; AES-GCM / ChaCha20 nonce = seq(4BE) || salt(8B); XChaCha20 nonce = SHA-256("tlsvpn-xchacha20-nonce-v1" || salt)[0:20] || seq(4BE).',
      batch_limits:'{batch} · weiches Limit 12 KiB · maximaler TLS-Klartext 16 KiB',frame:'Frame #{n} · padLen=0',final_frame:'Letzter Frame · padLen=N',
      flow:'Ethernet → 10-B-TLSVPN-Header → Aggregation (Go: Tail-padLen vor Versiegeln; Rust: Versiegeln, dann optionaler leerer seq=0-Cover-Frame) → TLS Write',
      control_note:'Protokoll-v7-Frames mit seq=0 umgehen die innere AEAD (weiterhin durch äußeres TLS geschützt). Einzelne Steuerframes nutzen bucket/off gemäß pad_mode. Typen: leer=Keepalive/Cover · 0x01=FEC-Parität · 0x02=FEC-Modus (16 B) · 0x07=active-paths-Bitmap (3 B) · 0x08/0x09=monotone Messprobe/Antwort (38 B: epoch/seq/reply_on/3×u64 ns) · 0x0A/0x0B=optionale ausgehandelte abs_owd-Wandzeit-Probe/Antwort (42 B, gemeinsames epoch/seq-Präfix mit 0x08/0x09; flags-Bit0 markiert unsynchronisierte Gegenseite bei beidseitigem clock_sync). Unbekannte, fehlerhafte oder nicht ausgehandelte Steuerframes trennen fail-closed.',
    },
    fr:{
      kpi_header:'En-tête du protocole',kpi_data_len:'Longueur des données (dataLen)',kpi_pad_len:'Longueur du padding (padLen)',kpi_batch:'Lot agrégé',
      tail_n:'fin N',soft:'limite souple',ethernet_frame:'Trame Ethernet de 1514 o',aead_tag:'Tag d’authentification AEAD de 16 o',inner_aead:'AEAD interne',
      header_desc:'En-tête big-endian fixe de 10 o. Exemple : dataLen=1514+16=1530, une trame de données ordinaire a padLen=0 et seq=42. dataLen inclut le tag AEAD et exclut le padding ; seq=0 transporte le plan de contrôle en clair.',
      aead_desc:'AES-256-GCM · AES-128-GCM · ChaCha20-Poly1305 · XChaCha20-Poly1305. AAD = dataLen (4 o BE) || padLen (2 o BE) || seq (4 o BE), soit 10 o (padLen lié depuis v4). Tous les algorithmes actuels utilisent un tag d’authentification de 16 o.',
      tail_desc:'Les trames de données sont d’abord agrégées avec padLen=0. Le padding optionnel aligné sur le MSS (≤ 10 % des octets utiles et ≤ 512 o) est ajouté à la dernière trame avant scellement dans Go, ou sous forme de trame de couverture seq=0 vide dédiée (dataLen=0, padLen=N) dans Rust. Les deux restent compatibles sans invalider l’AAD.',
      detail_desc:'Les octets de camouflage sont copiés depuis le pool aléatoire de 1 Mio du processus. Les clés dérivent de HKDF-SHA256 avec un salt aléatoire de 8 o ; AES-GCM / ChaCha20 nonce = seq(4BE) || salt(8B) ; XChaCha20 nonce = SHA-256("tlsvpn-xchacha20-nonce-v1" || salt)[0:20] || seq(4BE).',
      batch_limits:'{batch} · limite souple 12 Kio · texte clair TLS maximal 16 Kio',frame:'Trame nº {n} · padLen=0',final_frame:'Dernière trame · padLen=N',
      flow:'Ethernet → en-tête TLSVPN de 10 o → agrégation (Go : tail padLen puis scellement ; Rust : scellement puis trame de couverture seq=0 vide optionnelle) → écriture TLS',
      control_note:'Les trames v7 avec seq=0 contournent l’AEAD interne (protégées par le TLS externe). Les trames de contrôle autonomes utilisent le padding bucket/off via pad_mode. Types : vide=keepalive/couverture · 0x01=parité FEC · 0x02=mode FEC (16 o) · 0x07=bitmap active-paths (3 o) · 0x08/0x09=sonde/réponse monotone (38 o : epoch/seq/reply_on/3×u64 ns) · 0x0A/0x0B=sonde/réponse abs_owd négociée optionnelle (42 o, préfixe epoch/seq commun avec 0x08/0x09 ; bit0 de flags signale un pair non synchronisé si clock_sync est actif des deux côtés). Les trames inconnues, invalides ou non négociées sont rejetées fail-closed.',
    },
    ja:{
      kpi_header:'プロトコルヘッダー',kpi_data_len:'データ長 (dataLen)',kpi_pad_len:'パディング長 (padLen)',kpi_batch:'集約バッチ',
      tail_n:'末尾 N',soft:'ソフト上限',ethernet_frame:'1514 B Ethernet フレーム',aead_tag:'16 B AEAD 認証タグ',inner_aead:'内部 AEAD',
      header_desc:'固定 10 B のビッグエンディアンヘッダーです。例：dataLen=1514+16=1530、通常のデータフレームでは padLen=0、seq=42。dataLen には AEAD タグが含まれ、パディングは含まれません。seq=0 は平文制御プレーンです。',
      aead_desc:'AES-256-GCM · AES-128-GCM · ChaCha20-Poly1305 · XChaCha20-Poly1305。AAD = dataLen（4 B BE）|| padLen（2 B BE）|| seq（4 B BE）、計 10 B（v4 以降 padLen を認証対象に結合）。現在の全アルゴリズムは 16 B の認証タグを使用します。',
      tail_desc:'データフレームはまず padLen=0 で集約されます。任意の MSS 整列パディング（有効バッチの 10% 以下かつ 512 B 以下）は、Go では封印前に最終フレームへ付与し、Rust では専用の空 seq=0 カバーフレーム（dataLen=0、padLen=N）として追加します。両実装は完全互換で AAD を壊しません。',
      detail_desc:'カバーバイトはプロセス内の 1 MiB ランダムプールからコピーされます。鍵はランダム 8 B salt を用いた HKDF-SHA256 で派生。AES-GCM / ChaCha20 nonce = seq(4BE) || salt(8B)、XChaCha20 nonce = SHA-256("tlsvpn-xchacha20-nonce-v1" || salt)[0:20] || seq(4BE)。',
      batch_limits:'{batch} · ソフト上限 12 KiB · TLS 平文最大 16 KiB',frame:'フレーム #{n} · padLen=0',final_frame:'最終フレーム · padLen=N',
      flow:'Ethernet → 10 B TLSVPN ヘッダー → 集約（Go：末尾 padLen 確定後に封印、Rust：封印後に任意の空 seq=0 カバーフレーム追加）→ TLS Write',
      control_note:'プロトコル v7 の seq=0 フレームは内部 AEAD を迂回します（外側 TLS で保護）。単独の制御フレームは pad_mode の bucket/off パディングを使用します。種別：空=キープアライブ/カバー · 0x01=FEC パリティ · 0x02=FEC モード（16 B）· 0x07=active-paths ビットマップ（3 B）· 0x08/0x09=単調時計プローブ/応答（38 B：epoch/seq/reply_on/3×u64 ns）· 0x0A/0x0B=任意交渉の abs_owd 壁時計プローブ/応答（42 B、0x08/0x09 と共通の epoch/seq プレフィックス、flags bit0 で対端未同期を表示、双方で clock_sync 有効時）。未知・不正・未交渉の制御フレームは fail-closed で切断されます。',
    }
  };

  const base=FRAMEVIZ_I18N[LANG]||FRAMEVIZ_I18N.en;
  const detail=FRAMEVIZ_DETAIL_I18N[LANG]||FRAMEVIZ_DETAIL_I18N.en;
  const s={...base,...detail};
  const card=document.createElement('div');
  card.id='frameviz-card';
  card.className='st-block frameviz-card';
  card.innerHTML=`
    <style>
      .frameviz-card{column-span:all;margin-top:4px}.fv-head{display:flex;justify-content:space-between;gap:12px;align-items:flex-end;flex-wrap:wrap}.fv-sub{font-size:.78rem;color:var(--muted)}
      .fv-kpis{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:8px;margin:12px 0}.fv-mini,.fv-desc,.fv-batch{border:1px solid var(--border);border-radius:10px;padding:10px}.fv-mini span{display:block;color:var(--muted);font-size:.74rem}.fv-mini b{display:block;margin-top:4px;font:600 .91rem var(--mono,monospace)}
      .fv-track{display:flex;min-width:620px;min-height:72px;border:1px solid var(--border);border-radius:10px;overflow:hidden}.fv-seg{padding:10px 8px;border-right:1px solid var(--border);background:color-mix(in srgb,var(--card) 80%,var(--accent) 20%)}.fv-seg:last-child{border-right:0}.fv-seg b,.fv-seg small{display:block}.fv-seg small{margin-top:5px;color:var(--muted);font-family:var(--mono,monospace)}.fv-h{flex:0 0 18%}.fv-c{flex:1}.fv-t{flex:0 0 17%}.fv-p{flex:0 0 22%}
      .fv-descs{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:8px;margin-top:10px}.fv-desc{color:var(--muted);font-size:.8rem;line-height:1.5}.fv-desc b{display:block;color:var(--fg);margin-bottom:4px}.fv-batch{margin-top:10px}.fv-batch-row{display:flex;gap:5px;min-width:560px;margin-top:7px}.fv-batch-row span{flex:1;border:1px solid var(--border);border-radius:8px;padding:9px;text-align:center;font:12px var(--mono,monospace)}.fv-batch-row span:last-child{border-style:dashed}.fv-scroll{overflow-x:auto}.fv-flow,.fv-note{margin-top:9px;color:var(--muted);font-size:.79rem;line-height:1.5}.fv-flow{font-family:var(--mono,monospace);color:var(--fg)}
      @media(max-width:720px){.fv-kpis,.fv-descs{grid-template-columns:1fr 1fr}}
    </style>
    <div class="fv-head"><div><h3>${s.title}</h3><div class="fv-sub">${s.sub}</div></div><div class="fv-sub">${s.example}</div></div>
    <div class="fv-kpis"><div class="fv-mini"><span>${s.kpi_header}</span><b>10 B</b></div><div class="fv-mini"><span>${s.kpi_data_len}</span><b>1530 B</b></div><div class="fv-mini"><span>${s.kpi_pad_len}</span><b>0 B / ${s.tail_n}</b></div><div class="fv-mini"><span>${s.kpi_batch}</span><b>≤ 12 KiB ${s.soft}</b></div></div>
    <div class="fv-scroll"><div class="fv-track"><div class="fv-seg fv-h"><b>${s.header}</b><small>[dataLen:u32][padLen:u16][seq:u32]</small></div><div class="fv-seg fv-c"><b>${s.cipher}</b><small>${s.ethernet_frame}</small></div><div class="fv-seg fv-t"><b>${s.tag}</b><small>${s.aead_tag}</small></div><div class="fv-seg fv-p"><b>${s.tail}</b><small>0..min(10%, 512 B)</small></div></div></div>
    <div class="fv-descs">
      <div class="fv-desc"><b>${s.header}</b>${s.header_desc}</div>
      <div class="fv-desc"><b>${s.inner_aead}</b>${s.aead_desc}</div>
      <div class="fv-desc"><b>${s.tail}</b>${s.tail_desc}</div>
      <div class="fv-desc"><b>${s.detail}</b>${s.detail_desc}</div>
    </div>
    <div class="fv-batch"><div class="fv-sub">${s.batch_limits.replace('{batch}',s.batch)}</div><div class="fv-scroll"><div class="fv-batch-row"><span>${s.frame.replace('{n}','42')}</span><span>${s.frame.replace('{n}','43')}</span><span>${s.final_frame}</span></div></div></div>
    <div class="fv-flow">${s.flow}</div>
    <div class="fv-note">${s.control_note}</div>`;
  const host=root.querySelector('.st-grid')||root.querySelector('.status-grid')||root;
  host.appendChild(card);
})();
