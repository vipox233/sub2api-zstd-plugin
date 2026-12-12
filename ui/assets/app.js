(function () {
  'use strict';

  var MiB = 1024 * 1024;
  var defaults = {
    compression_enabled: true,
    min_body_bytes: 1024,
    max_body_bytes: 512 * MiB,
    max_in_flight: 4,
    zstd_level: 5,
    zstd_window_mib: 8,
    fallback_on_415: true,
    response_header_timeout_seconds: 600,
    proxy_mode: 'account',
    image_enabled: false,
    image_max_body_bytes: 0,
    image_resize_mode: 'fit1080',
    image_tool_resize_mode: 'fit1440',
    image_history_mode: 'off',
    image_jpeg_quality: 78,
    image_min_savings_bytes: 8 * 1024,
    image_workers: 0,
    image_timeout_seconds: 30,
    image_png_background: 'white'
  };
  var bridge;
  var savedConfig = null;
  var busy = false;
  var disposed = false;
  var stopResize = null;
  var elements = {};
  var ids = [
    'image_history_mode', 'preset-fast', 'preset-clear', 'preset-tiny', 'preset-state',
    'latency-text', 'latency-upload', 'latency-wait', 'latency-size', 'latency-note',
    'upload-rate', 'text-count', 'diagnosis', 'recent-count',
    'notice', 'config-form', 'config-fields', 'compression_enabled',
    'min_body_bytes', 'max_body_mib', 'max_in_flight', 'zstd_level', 'zstd_window_mib', 'fallback_on_415',
    'response_header_timeout_seconds', 'proxy_mode', 'proxy-help',
    'reload', 'save', 'test', 'refresh', 'memory-budget', 'save-state', 'stats-time', 'test-message',
    'stat-compressed', 'stat-before', 'stat-after', 'stat-saved',
    'status-details', 'status-json',
    'image_enabled', 'image_max_body_mib', 'image_resize_mode', 'image_tool_resize_mode',
    'image_jpeg_quality', 'image_min_savings_kib', 'image_workers', 'image_timeout_seconds', 'image_png_background',
    'stat-image-saved', 'stat-success', 'stat-recovery', 'stat-failures', 'stat-net', 'body-summary', 'outcome-summary',
    'stat-image-hit', 'stat-image-count', 'stat-image-replaced', 'stat-image-time',
    'image-skips', 'recent-empty', 'recent-table', 'recent-rows'
  ];
  ids.forEach(function (id) { elements[id] = document.getElementById(id); });

  function notice(message, kind) {
    elements.notice.textContent = message;
    elements.notice.className = 'notice' + (kind ? ' ' + kind : '');
  }

  function configWithDefaults(config) {
    if (!config || typeof config !== 'object' || Array.isArray(config)) {
      throw new Error('宿主返回的配置格式无效。');
    }
    var normalized = {};
    Object.keys(defaults).forEach(function (key) {
      normalized[key] = config[key] === undefined ? defaults[key] : config[key];
    });
    var legacy = config.image_resize_mode === undefined &&
      (config.image_max_long_edge !== undefined || config.image_min_savings_percent !== undefined);
    if (config.image_jpeg_quality === undefined || (legacy && config.image_jpeg_quality === 92)) {
      normalized.image_jpeg_quality = defaults.image_jpeg_quality;
    }
    if (legacy) normalized.image_min_savings_bytes = defaults.image_min_savings_bytes;
    return normalized;
  }

  function formConfig() {
    return {
      compression_enabled: elements.compression_enabled.checked,
      min_body_bytes: Number(elements.min_body_bytes.value),
      max_body_bytes: Number(elements.max_body_mib.value) * MiB,
      max_in_flight: Number(elements.max_in_flight.value),
      zstd_level: Number(elements.zstd_level.value),
      zstd_window_mib: Number(elements.zstd_window_mib.value),
      fallback_on_415: elements.fallback_on_415.checked,
      response_header_timeout_seconds: Number(elements.response_header_timeout_seconds.value),
      proxy_mode: elements.proxy_mode.value,
      image_enabled: elements.image_enabled.checked,
      image_max_body_bytes: Number(elements.image_max_body_mib.value) * MiB,
      image_resize_mode: elements.image_resize_mode.value,
      image_tool_resize_mode: elements.image_tool_resize_mode.value,
      image_history_mode: elements.image_history_mode.value,
      image_jpeg_quality: Number(elements.image_jpeg_quality.value),
      image_min_savings_bytes: Number(elements.image_min_savings_kib.value) * 1024,
      image_workers: Number(elements.image_workers.value),
      image_timeout_seconds: Number(elements.image_timeout_seconds.value),
      image_png_background: elements.image_png_background.value
    };
  }

  function isDirty() {
    return savedConfig !== null && JSON.stringify(formConfig()) !== JSON.stringify(savedConfig);
  }

  var presets = {
    clear: ['fit1080', 'fit1440', 'off', 78, '小字优先'],
    fast: ['fit720', 'fit720', 'fit540', 68, '低带宽'],
    tiny: ['fit720', 'fit720', 'fit360', 60, '极省流量']
  };

  Object.keys(presets).forEach(function (key) {
    var setting = presets[key];
    elements['preset-' + key].addEventListener('click', function () {
      if (busy || !savedConfig) return;
      elements.compression_enabled.checked = true;
      elements.image_enabled.checked = true;
      elements.image_resize_mode.value = setting[0];
      elements.image_tool_resize_mode.value = setting[1];
      elements.image_history_mode.value = setting[2];
      elements.image_jpeg_quality.value = setting[3];
      updateSaveState();
    });
  });

  function updateSaveState() {
    var dirty = isDirty(), name = '自定义';
    var config = formConfig();
    Object.keys(presets).forEach(function (key) {
      var setting = presets[key];
      var active = config.image_enabled && config.compression_enabled &&
        config.image_resize_mode === setting[0] && config.image_tool_resize_mode === setting[1] &&
        config.image_history_mode === setting[2] && config.image_jpeg_quality === setting[3];
      elements['preset-' + key].setAttribute('aria-pressed', String(active));
      if (active) name = setting[4];
    });
    elements['preset-state'].textContent = (dirty ? '待保存 · ' : '已保存 · ') + name +
      (config.image_enabled && config.image_history_mode !== 'off' ? ' · 历史图会降低清晰度，小字识别和坐标操作建议选小字优先。' : '');
    elements['save-state'].textContent = dirty ? '有未保存修改；自检前会先保存' : '配置已同步';
    elements['save-state'].className = 'save-state' + (dirty ? ' dirty' : '');
    elements['proxy-help'].textContent = elements.proxy_mode.value === 'direct'
      ? '直接连接上游，忽略账号代理。仅在服务器能够直接访问 ChatGPT 时使用。'
      : '使用 Sub2API 传入的账号代理；未配置代理的账号直接连接。';
    var maxMiB = Number(elements.max_body_mib.value);
    var concurrency = Number(elements.max_in_flight.value);
    elements['memory-budget'].textContent = (maxMiB === 0
      ? 'Zstd 请求体不限'
      : 'Zstd 请求体上限 ' + maxMiB + ' MiB') + '，大请求准备并发 ' + concurrency + '。每个缓冲超过 8 MiB 时溢写匿名临时文件。';
    elements['memory-budget'].className = 'hint budget';
  }

  function renderConfig(config) {
    var normalized = configWithDefaults(config);
    elements.compression_enabled.checked = normalized.compression_enabled;
    elements.min_body_bytes.value = normalized.min_body_bytes;
    elements.max_body_mib.value = normalized.max_body_bytes / MiB;
    elements.max_in_flight.value = normalized.max_in_flight;
    elements.zstd_level.value = normalized.zstd_level;
    elements.zstd_window_mib.value = normalized.zstd_window_mib;
    elements.fallback_on_415.checked = normalized.fallback_on_415;
    elements.response_header_timeout_seconds.value = normalized.response_header_timeout_seconds;
    elements.proxy_mode.value = normalized.proxy_mode;
    elements.image_enabled.checked = normalized.image_enabled;
    elements.image_max_body_mib.value = normalized.image_max_body_bytes / MiB;
    elements.image_resize_mode.value = normalized.image_resize_mode;
    elements.image_tool_resize_mode.value = normalized.image_tool_resize_mode;
    elements.image_history_mode.value = normalized.image_history_mode;
    elements.image_jpeg_quality.value = normalized.image_jpeg_quality;
    elements.image_min_savings_kib.value = normalized.image_min_savings_bytes / 1024;
    elements.image_workers.value = normalized.image_workers;
    elements.image_timeout_seconds.value = normalized.image_timeout_seconds;
    elements.image_png_background.value = normalized.image_png_background;
    savedConfig = normalized;
    updateSaveState();
  }

  function setBusy(value) {
    busy = value;
    elements['config-fields'].disabled = value || savedConfig === null;
    elements.reload.disabled = value || !bridge;
    elements.save.disabled = value || savedConfig === null;
    elements.test.disabled = value || savedConfig === null;
    elements.refresh.disabled = value || !bridge;
    elements['config-form'].setAttribute('aria-busy', String(value));
  }

  function readValidatedForm() {
    if (!elements['config-form'].reportValidity()) return null;
    var config = formConfig();
    var numericKeys = ['min_body_bytes', 'max_body_bytes', 'max_in_flight', 'response_header_timeout_seconds',
      'zstd_level', 'zstd_window_mib', 'image_max_body_bytes', 'image_jpeg_quality',
      'image_min_savings_bytes', 'image_workers', 'image_timeout_seconds'];
    for (var i = 0; i < numericKeys.length; i++) {
      if (!Number.isSafeInteger(config[numericKeys[i]])) {
        notice('数值设置需要填写有效整数。', 'error');
        return null;
      }
    }
    if (config.max_body_bytes !== 0 && config.min_body_bytes > config.max_body_bytes) {
      notice('最小请求体不能大于最大压缩请求体。', 'error');
      elements.min_body_bytes.focus();
      return null;
    }
    return config;
  }

  function describeError(error) {
    if (error && error.name === 'BridgeTimeoutError') {
      if (error.type === 'plugin.status' || error.type === 'config.load') {
        return '读取等待超时。请稍后再次读取配置或刷新统计。';
      }
      return '操作等待超时。宿主的管理员验证可能仍未完成；完成验证后，请点击「读取配置」核对实际保存结果。';
    }
    var message = error && typeof error.message === 'string' ? error.message : String(error || '未知错误');
    return '操作未完成：' + message.slice(0, 450);
  }

  function parseStatus(raw) {
    if (typeof raw === 'string') {
      try { raw = JSON.parse(raw); } catch (_) { return null; }
    }
    return raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : null;
  }

  function numberAt(object, keys) {
    for (var i = 0; i < keys.length; i++) {
      var value = object[keys[i]];
      if (typeof value === 'number' && Number.isFinite(value) && value >= 0) return value;
      if (typeof value === 'string' && /^\d+$/.test(value) && Number.isFinite(Number(value))) return Number(value);
    }
    return null;
  }

  function bytesLabel(value) {
    if (value === null) return '—';
    if (value < 1024) return value.toLocaleString('zh-CN') + ' B';
    if (value < MiB) return (value / 1024).toFixed(1) + ' KiB';
    if (value < 1024 * MiB) return (value / MiB).toFixed(2) + ' MiB';
    return (value / (1024 * MiB)).toFixed(2) + ' GiB';
  }

  var skipLabels = {
    request_limit: '请求体超限', part_limit: '图片项超限', format_or_limit: '格式或单图大小超限',
    external_url: '外链图片', no_gain: '节省不足', invalid_data_url: 'Data URL 无效',
    invalid_webp: 'WebP 无效', animated_webp: '动画 WebP',
    invalid_jpeg: 'JPEG 无效', invalid_png: 'PNG 无效', animated_png: '动画 PNG',
    timeout: '图片处理超时', scan_timeout: '扫描超时', invalid_json: 'JSON 扫描失败',
    read_error: '图片暂时读取失败', encode_error: '编码失败'
  };

  function skipsLabel(skips) {
    if (!skips || typeof skips !== 'object') return '';
    return Object.keys(skips).filter(function (reason) {
      return numberAt(skips, [reason]) > 0;
    }).sort(function (a, b) {
      return skips[b] - skips[a] || a.localeCompare(b);
    }).map(function (reason) {
      return (Object.hasOwn(skipLabels, reason) ? skipLabels[reason] : reason) + ' ' + Number(skips[reason]).toLocaleString('zh-CN');
    }).join(' · ');
  }

  function millisecondsLabel(value) {
    return value === null ? '—' : value.toFixed(1) + ' ms';
  }

  function timeLabel(value) {
    if (value === null) return '—';
    return value >= 1000 ? (value / 1000).toFixed(2) + ' s' : millisecondsLabel(value);
  }

  function median(values) {
    if (!values.length) return null;
    values.sort(function (a, b) { return a - b; });
    var mid = Math.floor(values.length / 2);
    return values.length % 2 ? values[mid] : (values[mid - 1] + values[mid]) / 2;
  }

  // Retries can contribute bytes from several uploads, but upload_ms only
  // measures the last write. Compute the rate from single, complete uploads.
  function renderSpeed(rows) {
    var texts = [], sizes = [], uploads = [], waits = [], prep = [], acquire = [];
    var largeBytes = 0, largeTime = 0, subsecond = 0, canceled = 0, slowest = null;
    rows.forEach(function (r) {
      if (r.outcome === 'canceled') canceled++;
      if (!(r.upstream_status >= 200 && r.upstream_status < 300)) return;
      var text = numberAt(r, ['first_text_ms']);
      if (text > 0) {
        texts.push(text);
        if (text < 1000) subsecond++;
      }
      if (!Array.isArray(r.transfers) || r.transfers.length !== 1) return;
      var t = r.transfers[0] || {};
      var bytes = numberAt(t, ['body_read_bytes']), upload = numberAt(t, ['upload_ms']);
      var wait = numberAt(t, ['wait_ms']);
      if (t.body_reopens || t.connections !== 1 || !(bytes > 0 && upload > 0) ||
          bytes !== r.planned_body_bytes || t.evidence !== 'response_headers' || wait === null) return;
      sizes.push(bytes);
      uploads.push(upload);
      waits.push(wait);
      prep.push((numberAt(r, ['prepare_ms']) || 0) + (numberAt(r, ['queue_ms']) || 0));
      acquire.push(numberAt(t, ['acquire_ms']) || 0);
      if (bytes >= 64 * 1024) {
        largeBytes += bytes;
        largeTime += upload;
      }
    });
    elements['recent-count'].textContent = rows.length + ' 笔已结束 · ' + canceled + ' 笔取消';
    elements['latency-text'].textContent = timeLabel(median(texts));
    elements['text-count'].textContent = texts.length ? '1 秒内 ' + subsecond + ' / ' + texts.length + ' 笔' : '暂无文本片段';
    elements['latency-upload'].textContent = timeLabel(median(uploads));
    elements['latency-wait'].textContent = timeLabel(median(waits));
    elements['latency-size'].textContent = bytesLabel(median(sizes));
    elements['upload-rate'].textContent = largeTime ? '大包约 ' + (largeBytes * 8 / (largeTime * 1000)).toFixed(2) + ' Mbps' : '暂无 ≥64 KiB 样本';
    elements['latency-note'].textContent = '最近 ' + rows.length + ' 笔中，' + texts.length + ' 笔 2xx 有正文，' +
      sizes.length + ' 笔 2xx 单次完整上传。大包速率按插件读体量和本地写入时间估算。';
    var message = '等待完整的上传与响应时间记录';
    if (sizes.length) {
      var stages = [
        ['准备与排队', median(prep), '展开记录查看排队、图片编码和 Zstd 用时。'],
        ['连接', median(acquire), '查看代理握手、TLS 耗时和连接复用情况。'],
        ['上传', median(uploads), '多轮带图时可试用低带宽预设。缓存命中仍会发送图片。'],
        ['等首字节', median(waits), '上传结束后仍在等待网络或上游处理。']
      ];
      slowest = stages.sort(function (a, b) { return b[1] - a[1]; })[0];
      message = '首字节前，' + slowest[0] + '中位数最长（' + timeLabel(slowest[1]) + '）。' + slowest[2];
    }
    elements.diagnosis.textContent = message;
  }

  function renderRecent(records) {
    var rows = Array.isArray(records) ? records.filter(function (record) {
      return record && typeof record === 'object';
    }).slice(0, 30) : [];
    renderSpeed(rows);
    elements['recent-rows'].replaceChildren();
    elements['recent-table'].hidden = rows.length === 0;
    elements['recent-empty'].hidden = rows.length !== 0;
    rows.forEach(function (record) {
      var row = document.createElement('tr');
      function cell(text) {
        var td = document.createElement('td');
        td.textContent = text;
        row.appendChild(td);
        return td;
      }
      var at = new Date(record.at);
      cell(Number.isNaN(at.getTime()) ? '—' : at.toLocaleTimeString('zh-CN', { hour12: false }));
      var result = cell('');
      result.className = 'outcome-' + (record.outcome === 'complete' && record.upstream_status < 300 ? 'ok' : record.outcome === 'canceled' ? 'cancel' : 'warn');
      var details = document.createElement('details');
      var summary = document.createElement('summary');
      var outcomes = { complete: '完成', failed: '故障', canceled: '已取消', closed_early: '提前关闭' };
      summary.textContent = [record.upstream_status, outcomes[record.outcome], record.error_code,
        record.recovered ? '连接已恢复' : '', record.fallback_415 ? '415 明文回退' : ''].filter(Boolean).join(' · ') || '明细';
      details.appendChild(summary);
      result.appendChild(details);
      function detail(value) {
        var line = document.createElement('p');
        line.textContent = value;
        details.appendChild(line);
      }
      var transfers = Array.isArray(record.transfers) ? record.transfers : [];
      var last = transfers[transfers.length - 1] || {};
      if (record.reason) detail(record.reason);
      if (record.retry_reason) detail('重试原因 ' + record.retry_reason);
      detail('换图后 ' + bytesLabel(numberAt(record, ['after_image_bytes'])) +
        ' · 最终请求体 ' + bytesLabel(numberAt(record, ['planned_body_bytes'])) +
        ' · 累计本地读体 ' + bytesLabel(numberAt(record, ['wire_bytes'])));
      var skips = skipsLabel(record.skips);
      if (record.image_counts_known || skips) detail('替换 ' + (record.replaced || 0) + ' 张 · 缓存命中 ' +
        (record.cache_hits || 0) + ' 张' + (skips ? ' · ' + skips : ''));
      if (record.history_replaced) detail('精简历史图 ' + record.history_replaced + ' 张 · 比原始图片 URL 少 ' +
        bytesLabel(numberAt(record, ['history_saved_bytes'])) + '（Zstd 前）');
      if (record.image_counts_known && record.original_bytes >= record.input_image_bytes) {
        detail('已识别图片 URL ' + bytesLabel(record.input_image_bytes) + ' · 其余 JSON ' +
          bytesLabel(record.original_bytes - record.input_image_bytes) + ' · 跳过的图片 URL ' +
          bytesLabel(numberAt(record, ['skipped_image_bytes'])));
      }
      detail('准备排队 ' + millisecondsLabel(numberAt(record, ['queue_ms'])) + ' · 换图 ' +
        millisecondsLabel(numberAt(record, ['image_milliseconds'])) + ' · Zstd ' +
        millisecondsLabel(numberAt(record, ['zstd_milliseconds'])));
      var evidence = {before_request: '业务请求尚未发出', unknown: '上游接收状态未知',
        written_locally: '本地写入完成', response_headers: '已收到响应头'};
      transfers.forEach(function (t, i) {
        detail('第 ' + (i + 1) + ' 次 · ' + (t.status || t.error || '—') + ' · ' +
          (evidence[t.evidence] || '—') + (t.cause ? ' · ' + t.cause : '') + ' · 本地读体 ' + bytesLabel(numberAt(t, ['body_read_bytes'])) +
          ' · ' + (t.connections ? (t.reused ? '复用连接' : '新连接') : '未取得连接') +
          (t.tls_resumed ? ' · TLS 会话已恢复' : '') +
          (t.body_reopens ? ' · 重开请求体 ' + t.body_reopens + ' 次' : ''));
        detail('DNS / TCP / 代理握手 / TLS / 获取连接 / 上传 / 等首字节  ' +
          ['dns_ms','tcp_ms','proxy_connect_ms','tls_ms','acquire_ms','upload_ms','wait_ms'].map(function(k) {
            return millisecondsLabel(numberAt(t, [k]));
          }).join(' / '));
      });
      if (record.protocol) detail(record.protocol + ' · 首批响应数据 ' + millisecondsLabel(numberAt(record, ['first_body_ms'])) + ' · 响应读取 ' + bytesLabel(numberAt(record, ['response_bytes'])) +
        ' · 响应流 ' + millisecondsLabel(numberAt(record, ['stream_ms'])));
      cell(bytesLabel(numberAt(record, ['original_bytes'])) + ' → ' + bytesLabel(numberAt(record, ['wire_bytes'])));
      cell(timeLabel(numberAt(record, ['prepare_ms'])));
      cell(timeLabel(numberAt(last, ['upload_ms'])));
      cell(timeLabel(numberAt(last, ['wait_ms'])));
      cell(timeLabel(numberAt(record, ['first_text_ms']))).className = 'text-time';
      elements['recent-rows'].appendChild(row);
    });
  }

  function renderImageStats(stats) {
    var saving = numberAt(stats, ['saving_percent']);
    elements['stat-image-saved'].textContent = saving === null ? '—' : saving.toFixed(1) + '%';
    var hits = numberAt(stats, ['cache_hits']);
    var misses = numberAt(stats, ['cache_misses']);
    elements['stat-image-hit'].textContent = hits + misses > 0 ? (100 * hits / (hits + misses)).toFixed(1) + '%' : '—';
    var images = numberAt(stats, ['images']);
    elements['stat-image-count'].textContent = images === null ? '—' : images.toLocaleString('zh-CN');
    var count = numberAt(stats, ['replaced']);
    elements['stat-image-replaced'].textContent = count === null ? '—' : count.toLocaleString('zh-CN');
    var time = numberAt(stats, ['average_processing_milliseconds']);
    elements['stat-image-time'].textContent = millisecondsLabel(time);
    elements['image-skips'].textContent = skipsLabel(stats.skips) || '—';
  }

  function renderTotals(totals, socketWrite) {
    function count(key) { var n = numberAt(totals, [key]); return n === null ? '—' : n.toLocaleString('zh-CN'); }
    elements['stat-success'].textContent = count('complete_2xx') + ' / ' + count('finalized');
    elements['stat-recovery'].textContent = count('recovered') + ' / ' + count('retried');
    elements['stat-failures'].textContent = count('failed');
    var original = numberAt(totals, ['original_bytes']), read = numberAt(totals, ['read_bytes']);
    elements['stat-net'].textContent = original > 0 && read !== null ? (100 * (1 - read / original)).toFixed(1) + '%' : '—';
    elements['body-summary'].textContent = original === null ? '' : '完整读体且收到响应头的 ' + count('complete_bodies') +
      ' 笔：原始 ' + bytesLabel(original) + ' → 换图后 ' + bytesLabel(numberAt(totals, ['selected_bytes'])) +
      ' → 累计本地读体 ' + bytesLabel(read) + '（含重试）。本进程套接字累计写入 ' + bytesLabel(socketWrite == null ? null : socketWrite) + '，含 CONNECT、TLS 和协议头。';
    elements['outcome-summary'].textContent = numberAt(totals, ['finalized']) === null ? '' :
      '其他 HTTP 状态 ' + count('http_errors') + ' · 已取消 ' + count('canceled') + ' · 提前关闭 ' + count('closed_early') +
      '。统计自本进程启动累计。';
  }

  function renderStats(result) {
    if (!result || typeof result !== 'object') throw new Error('宿主没有返回有效测试结果。');
    var snapshot = parseStatus(result.status_json || result.stats || result.status);
    if (!snapshot || (snapshot.stats !== undefined && (!snapshot.stats || typeof snapshot.stats !== 'object' || Array.isArray(snapshot.stats)))) {
      ['stat-compressed', 'stat-before', 'stat-after', 'stat-saved'].forEach(function (id) { elements[id].textContent = '—'; });
      renderTotals({});
      renderImageStats({});
      renderRecent([]);
      elements['status-json'].textContent = '';
      elements['status-details'].hidden = true;
      elements['stats-time'].textContent = '没有可显示的统计';
      throw new Error('宿主没有返回可解析的统计快照。');
    }
    var stats = snapshot.stats && typeof snapshot.stats === 'object' ? snapshot.stats : snapshot;
    var compressed = numberAt(stats, ['compressed_requests']);
    var before = numberAt(stats, ['original_bytes']);
    var after = numberAt(stats, ['wire_bytes']);
    elements['stat-compressed'].textContent = compressed === null ? '—' : compressed.toLocaleString('zh-CN');
    elements['stat-before'].textContent = bytesLabel(before);
    elements['stat-after'].textContent = bytesLabel(after);
    var percentage = typeof stats.saving_percent === 'number' && Number.isFinite(stats.saving_percent)
      ? stats.saving_percent : before !== null && after !== null && before > 0 ? 100 * (before - after) / before : null;
    elements['stat-saved'].textContent = !before || percentage === null ? '—' : percentage.toFixed(1) + '%';
    renderTotals(snapshot.transfer_totals || {}, numberAt(stats, ['socket_write_bytes']));
    renderImageStats(snapshot.images || {});
    renderRecent(snapshot.recent_requests);
    elements['status-json'].textContent = JSON.stringify(snapshot, null, 2);
    elements['status-details'].hidden = false;
    elements['stats-time'].textContent = '更新于 ' + new Date().toLocaleTimeString('zh-CN', { hour12: false });
    if (typeof result.message === 'string' && result.success !== undefined) {
      elements['test-message'].textContent = result.message + ' 本地自检不访问 OpenAI，不代表上游实测。';
    }
  }

  async function refreshStatus() {
    if (busy || disposed || !bridge) return;
    setBusy(true);
    try {
      var result = await bridge.status();
      renderStats(result);
      notice(result.healthy === false ? '插件当前状态异常，请查看插件管理页。' : '已刷新当前进程统计，未修改配置。', result.healthy === false ? 'warning' : 'success');
    } catch (error) {
      if (!disposed) notice(describeError(error), 'error');
    } finally {
      if (!disposed) setBusy(false);
    }
  }

  async function loadConfig() {
    if (busy || disposed) return;
    setBusy(true);
    notice('正在读取已保存配置…');
    try {
      renderConfig(await bridge.loadConfig());
      notice('已读取配置。保存后对新请求生效。', 'success');
      try {
        var status = await bridge.status();
        renderStats(status);
        if (status.healthy === false) notice('配置已读取，但插件当前状态异常，请查看插件管理页。', 'warning');
      } catch (statusError) {
        if (!disposed) notice('配置已读取，统计暂不可用。' + describeError(statusError), 'warning');
      }
    } catch (error) {
      if (!disposed) notice(describeError(error), 'error');
    } finally {
      if (!disposed) setBusy(false);
    }
  }

  async function saveConfig() {
    if (busy || disposed || savedConfig === null) return;
    var config = readValidatedForm();
    if (!config) return;
    setBusy(true);
    notice('正在保存配置；如宿主弹出管理员验证，请完成验证。');
    try {
      renderConfig(await bridge.saveConfig(config));
      notice('配置已保存，对新请求生效。', 'success');
    } catch (error) {
      if (!disposed) notice(describeError(error), 'error');
    } finally {
      if (!disposed) setBusy(false);
    }
  }

  async function testConfig() {
    if (busy || disposed || savedConfig === null) return;
    var config = readValidatedForm();
    if (!config) return;
    var mustSave = isDirty();
    setBusy(true);
    try {
      if (mustSave) {
        notice('先保存当前修改；如宿主弹出管理员验证，请完成验证。');
        renderConfig(await bridge.saveConfig(config));
      }
      notice('正在对已保存配置进行本地压缩自检；如宿主弹出管理员验证，请完成验证。');
      var result = await bridge.testConfig();
      renderStats(result);
      if (result.success === false) {
        notice('本地自检未通过：' + (typeof result.message === 'string' ? result.message : '请查看详细统计。'), 'error');
      } else {
        notice('本地压缩自检已完成，统计已更新；尚未进行 OpenAI 上游实测。', 'success');
      }
    } catch (error) {
      if (!disposed) notice(describeError(error), 'error');
    } finally {
      if (!disposed) setBusy(false);
    }
  }

  function dispose() {
    if (disposed) return;
    disposed = true;
    if (stopResize) stopResize();
    if (bridge) bridge.dispose();
  }

  elements['config-form'].addEventListener('submit', function (event) { event.preventDefault(); saveConfig(); });
  elements['config-form'].addEventListener('input', updateSaveState);
  elements['config-form'].addEventListener('change', updateSaveState);
  // The host sandbox allows scripts only. Native form submission is blocked.
  elements.save.addEventListener('click', saveConfig);
  elements.reload.addEventListener('click', loadConfig);
  elements.test.addEventListener('click', testConfig);
  elements.refresh.addEventListener('click', refreshStatus);
  window.addEventListener('pagehide', dispose);
  window.addEventListener('beforeunload', dispose);

  try {
    bridge = window.Sub2ApiPluginBridge.create();
    bridge.ready();
    stopResize = bridge.autoResize(document.querySelector('.shell'));
    loadConfig();
  } catch (_) {
    notice('请从 Sub2API 后台的插件配置页打开此页面；直接打开文件无法读取或保存配置。', 'warning');
    elements['save-state'].textContent = '尚未连接宿主';
    elements.reload.disabled = true;
    elements.refresh.disabled = true;
  }
})();
