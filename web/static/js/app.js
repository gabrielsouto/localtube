/*
 * LocalTube: page behavior (Alpine.js, HTMX, Plyr and tus-js-client, no build step).
 */
(function () {
    'use strict';

    /* Translations: the code uses English; other languages map English to their own text. */
    var LANG = (document.documentElement.lang || 'en').toLowerCase();
    var DICT = {
        pt: {
            'less than 1 min': 'menos de 1 min',
            'This file does not look like a video.': 'Este arquivo não parece ser um vídeo.',
            'Error': 'Erro',
            'The upload finished, but the video did not show up in the library.': 'O envio terminou, mas o vídeo não apareceu na biblioteca.',
            'No connection to the computer. Check the Wi-Fi.': 'Sem conexão com o computador. Verifique o Wi-Fi.',
            'Connection lost, trying again…': 'Conexão perdida, tentando de novo…',
            'Conversion failed.': 'Falha na conversão.',
            'waiting': 'aguardando',
            'preparing…': 'preparando…',
            'Uploading {pct}% · {sent} of {size}': 'Enviando {pct}% · {sent} de {size}',
            '{eta} left': 'faltam {eta}',
            '{pct}% sent': '{pct}% enviado',
            'Uploaded · waiting to convert': 'Enviado · na fila para converter',
            'Uploaded · converting {pct}%': 'Enviado · convertendo {pct}%',
            'Ready to watch': 'Pronto para assistir',
            'This video is already in LocalTube': 'Este vídeo já está no LocalTube',
            '{done} of {total} uploaded': '{done} de {total} enviados',
        },
    };
    var dict = DICT[LANG.split('-')[0]] || {};
    var t = function (msg, vars) {
        var s = dict[msg] || msg;
        for (var k in vars || {}) s = s.split('{' + k + '}').join(vars[k]);
        return s;
    };

    var store = {
        get: function (k) { try { return localStorage.getItem(k); } catch (e) { return null; } },
        set: function (k, v) { try { localStorage.setItem(k, v); } catch (e) {} },
        del: function (k) { try { localStorage.removeItem(k); } catch (e) {} },
    };

    var fmtBytes = function (n) {
        if (n == null) return '';
        var u = ['B', 'KB', 'MB', 'GB', 'TB'];
        var i = 0;
        while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
        return n.toLocaleString(LANG, { maximumFractionDigits: i >= 2 ? 1 : 0 }) + ' ' + u[i];
    };

    var fmtEta = function (s) {
        if (!isFinite(s) || s <= 0) return '';
        if (s < 60) return t('less than 1 min');
        var m = Math.round(s / 60);
        if (m < 60) return m + ' min';
        return Math.floor(m / 60) + ' h ' + (m % 60) + ' min';
    };

    /* tusd error message: "ERR_REJECTED: Not enough space..." -> "Not enough space..." */
    var tusMessage = function (body) {
        return String(body || '').replace(/^ERR_[A-Z_]+:\s*/, '').trim();
    };

    document.addEventListener('alpine:init', function () {
        /* Layout: theme, side menu, search on phones */
        /* Channel name and @handle: the handle follows the name until it is edited by hand */
        window.Alpine.data('channelForm', function (name, handle, existing) {
            var clean = function (s) {
                return String(s || '').toLowerCase().normalize('NFD').replace(/[̀-ͯ]/g, '')
                    .replace(/[^a-z0-9._-]+/g, '').slice(0, 30);
            };
            return {
                name: name || '',
                handle: handle || '',
                touched: !!existing || !!handle,
                clean: clean,
                suggest: function () {
                    if (!this.touched) this.handle = clean(this.name.replace(/\s+/g, '.')).replace(/^[._-]+/, '');
                },
            };
        });

        window.Alpine.data('layout', function (fullWidth) {
            return {
                mini: store.get('lt-mini') === '1',
                drawer: false,
                searchOpen: false,
                toggleMenu: function () {
                    if (fullWidth || window.innerWidth < 1024) {
                        this.drawer = !this.drawer;
                    } else {
                        this.mini = !this.mini;
                        store.set('lt-mini', this.mini ? '1' : '0');
                    }
                },
                toggleTheme: function () {
                    var dark = !document.documentElement.classList.contains('dark');
                    document.documentElement.classList.toggle('dark', dark);
                    store.set('lt-theme', dark ? 'dark' : 'light');
                    var meta = document.querySelector('meta[name=theme-color]');
                    if (meta) meta.setAttribute('content', dark ? '#0f0f0f' : '#ffffff');
                },
                openSearch: function () {
                    var self = this;
                    this.searchOpen = true;
                    this.$nextTick(function () { self.$refs.mobileSearch.focus(); });
                },
            };
        });

        /*
         * Resumable uploads with the tus protocol (tus-js-client).
         *
         * Before each file, /api/uploads/check says whether it is already in the library and whether
         * it started uploading before (on this or another device): then it continues from the last byte.
         * The file goes up in parts; if the Wi-Fi drops or the screen locks, it retries where it stopped.
         */
        window.Alpine.data('uploader', function (config) {
            return {
                config: config,
                files: [],
                busy: false,
                dragging: false,
                wakeLock: null,
                patience: 3000, // ms without progress before asking the server what arrived
                seq: 0,
                pollTimer: null,

                add: function (list) {
                    var exts = config.extensions || [];
                    for (var i = 0; i < list.length; i++) {
                        var file = list[i];
                        var ext = (file.name.split('.').pop() || '').toLowerCase();
                        var ok = (file.type && file.type.indexOf('video/') === 0) || exts.indexOf(ext) !== -1;
                        this.files.push({
                            key: ++this.seq,
                            file: file,
                            name: file.name,
                            size: file.size,
                            sent: 0,
                            speed: 0,
                            status: ok ? 'waiting' : 'error',
                            error: ok ? null : t('This file does not look like a video.'),
                            tries: 0,
                            item: null,
                            progress: 0,
                            id: null,
                            uploadUrl: null,
                        });
                    }
                    this.run();
                },

                /* Cancels an upload: stops the current part and deletes what already reached the computer */
                cancel: function (f) {
                    f.cancelled = true;
                    if (this.currentFile === f && this.upload) {
                        this.upload.abort(true).catch(function () {});
                        this.upload = null;
                    } else if (f.uploadUrl) {
                        fetch(f.uploadUrl, { method: 'DELETE', headers: { 'Tus-Resumable': '1.0.0' } }).catch(function () {});
                    }
                    if (this.currentFile === f && this.kick) this.kick();
                    if (this.currentFile === f && this.wake) this.wake();
                    var i = this.files.indexOf(f);
                    if (i !== -1) this.files.splice(i, 1);
                },

                canCancel: function (f) {
                    return ['waiting', 'starting', 'uploading', 'retrying'].indexOf(f.status) !== -1;
                },

                sendAnyway: function (f) {
                    f.force = true;
                    this.retry(f);
                },

                retry: function (f) {
                    f.status = 'waiting';
                    f.error = null;
                    f.tries = 0;
                    this.run();
                },

                run: async function () {
                    if (this.busy) return;
                    this.busy = true;
                    await this.lockScreen();
                    var next;
                    while ((next = this.files.find(function (f) { return f.status === 'waiting'; }))) {
                        await this.uploadOne(next);
                    }
                    this.busy = false;
                    this.releaseScreen();
                },

                uploadOne: async function (f) {
                    this.currentFile = f;
                    f.status = 'starting';
                    f.error = null;
                    try {
                        // the last answer may have been lost: had the upload already finished?
                        if (f.id && await this.finishIfDone(f)) return;

                        var res = await this.request(config.checkUrl, {
                            method: 'POST',
                            headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
                            body: JSON.stringify({ filename: f.name, size: f.size, force: !!f.force }),
                        });
                        var data = await res.json().catch(function () { return {}; });
                        if (f.cancelled) return;
                        if (!res.ok) throw { message: data.error || (t('Error') + ' ' + res.status), permanent: res.status < 500 || res.status === 507 };
                        if (data.duplicate) {
                            f.item = data.item;
                            f.status = 'duplicate';
                            return;
                        }
                        f.status = 'uploading';
                        await this.send(f, data.resumeUrl || f.uploadUrl);
                        if (f.cancelled) return;
                        if (!(await this.finishIfDone(f))) throw { message: t('The upload finished, but the video did not show up in the library.') };
                    } catch (e) {
                        if (f.cancelled) return;
                        if (e && e.permanent) {
                            f.status = 'error';
                            f.error = e.message;
                            return;
                        }
                        if (e && e.kicked) { // back on screen: try again right away
                            f.status = 'waiting';
                            return;
                        }
                        if (e && e.lost) { // only the answer was lost: go on as soon as the old connection closes
                            await this.nap(300);
                            if (!f.cancelled) f.status = 'waiting';
                            return;
                        }
                        // network dropped, upload stalled, screen locked, server restarted: wait and retry
                        f.tries++;
                        if (f.tries > 60) {
                            f.status = 'error';
                            f.error = t('No connection to the computer. Check the Wi-Fi.');
                            return;
                        }
                        f.status = 'retrying';
                        // fetch's own errors (no network, timeout) have no friendly message
                        f.error = (e && !(e instanceof Error) && e.message) || t('Connection lost, trying again…');
                        await this.nap(Math.min(20, Math.pow(2, Math.min(f.tries, 5))) * 1000);
                        if (!f.cancelled) f.status = 'waiting';
                    }
                },

                /* Sends the file with tus; resolves when the last byte arrives */
                send: function (f, resumeUrl) {
                    var self = this;
                    return new Promise(function (resolve, reject) {
                        var last = Date.now();
                        var settled = false;
                        var watchdog = null;
                        var asking = false;
                        var mark = { bytes: f.sent, time: performance.now() };
                        var settle = function (fn, arg) {
                            if (settled) return;
                            settled = true;
                            clearInterval(watchdog);
                            self.upload = null;
                            self.kick = null;
                            fn(arg);
                        };
                        var upload = new window.tus.Upload(f.file, {
                            endpoint: config.tusUrl,
                            uploadUrl: resumeUrl || null,
                            chunkSize: config.chunkSize,
                            retryDelays: null, // retries happen out here (see uploadOne)
                            storeFingerprintForResuming: false,
                            metadata: { filename: f.name, filetype: f.file.type || '' },
                            onUploadUrlAvailable: function () {
                                f.uploadUrl = upload.url;
                                f.id = upload.url.split('/').pop();
                            },
                            onProgress: function (sent) {
                                last = Date.now();
                                f.sent = sent;
                                var now = performance.now();
                                var secs = (now - mark.time) / 1000;
                                if (secs >= 1) {
                                    var inst = (sent - mark.bytes) / secs;
                                    if (inst >= 0) f.speed = f.speed ? f.speed * 0.7 + inst * 0.3 : inst;
                                    mark = { bytes: sent, time: now };
                                }
                            },
                            onChunkComplete: function () { last = Date.now(); f.tries = 0; },
                            onSuccess: function () { settle(resolve); },
                            onError: function (err) {
                                var res = err && err.originalResponse;
                                var status = res ? res.getStatus() : 0;
                                var msg = res ? tusMessage(res.getBody()) : '';
                                var permanent = status === 507 || status === 413 || status === 415 || status === 400 || status === 403;
                                settle(reject, { message: msg || null, permanent: permanent, status: status });
                            },
                        });
                        self.upload = upload;
                        // Some phones send a whole part and never see the answer to it. When nothing
                        // moves for a moment, ask the server what it has: if everything sent is there,
                        // go on with the next part instead of waiting for the 20 s below. If not even
                        // this question gets an answer, a new connection is what helps.
                        var askServer = async function () {
                            asking = true;
                            var sent = f.sent;
                            var goOn = false;
                            try {
                                var r = await self.request(config.uploadUrl + encodeURIComponent(f.id), { headers: { Accept: 'application/json' } }, 3000);
                                var d = r.ok ? await r.json() : {};
                                if (d.done && !settled) {
                                    upload.abort();
                                    settle(resolve);
                                }
                                goOn = d.received >= sent && d.received < f.size;
                            } catch (e) {
                                goOn = true;
                            }
                            asking = false;
                            // f.jumped must grow every time, so this can't go around in circles
                            if (settled || !goOn || f.sent !== sent || sent <= (f.jumped || 0)) return;
                            f.jumped = sent;
                            f.tries = 0;
                            self.patience = 1000; // it will probably happen again on the next part
                            upload.abort();
                            settle(reject, { network: true, lost: true });
                        };
                        // If no byte goes out for 20 s, abort and retry: on iPhones a connection can
                        // hang forever after Safari goes to the background.
                        watchdog = setInterval(function () {
                            var quiet = Date.now() - last;
                            if (quiet > 20000) {
                                upload.abort();
                                settle(reject, { network: true });
                            } else if (quiet > self.patience && f.id && !asking) {
                                askServer();
                            }
                        }, 1000);
                        self.kick = function () {
                            upload.abort();
                            settle(reject, { network: true, kicked: true });
                        };
                        upload.start();
                    });
                },

                /*
                 * fetch with a time limit (15 s). Without signal a request can hang for minutes; this way
                 * it becomes "connection lost" and goes into the retries. Coming back to the
                 * page also aborts it (see init).
                 */
                request: function (url, opts, limit) {
                    var self = this;
                    var ctrl = new AbortController();
                    var timer = setTimeout(function () { ctrl.abort(); }, limit || 15000);
                    self.ctrl = ctrl;
                    opts = Object.assign({}, opts || {}, { signal: ctrl.signal });
                    return fetch(url, opts).finally(function () {
                        clearTimeout(timer);
                        if (self.ctrl === ctrl) self.ctrl = null;
                    });
                },

                /* Asks the server whether the upload finished; if so, marks it as uploaded */
                finishIfDone: async function (f) {
                    var r = await this.request(config.uploadUrl + encodeURIComponent(f.id), { headers: { Accept: 'application/json' } });
                    if (r.status === 404) {
                        f.id = null;
                        f.uploadUrl = null;
                        return false;
                    }
                    var d = await r.json();
                    if (!d.done) return false;
                    f.sent = f.size;
                    f.item = d.item;
                    f.status = 'queued';
                    f.tries = 0;
                    this.watchConversion();
                    return true;
                },

                /* A wait that can be interrupted (e.g. when coming back to the tab) */
                nap: function (ms) {
                    var self = this;
                    return new Promise(function (resolve) {
                        var t = setTimeout(function () { self.wake = null; resolve(); }, ms);
                        self.wake = function () { clearTimeout(t); self.wake = null; resolve(); };
                    });
                },

                /* After the upload, follows the conversion until it is ready */
                watchConversion: function () {
                    if (this.pollTimer) return;
                    var self = this;
                    var tick = async function () {
                        var waiting = self.files.filter(function (f) {
                            return f.item && (f.status === 'queued' || f.status === 'processing');
                        });
                        if (!waiting.length) { self.pollTimer = null; return; }
                        try {
                            var slugs = waiting.map(function (f) { return f.item.slug; }).join(',');
                            var r = await fetch(config.statusUrl + '?slugs=' + encodeURIComponent(slugs), { headers: { Accept: 'application/json' } });
                            var data = await r.json();
                            (data.items || []).forEach(function (row) {
                                waiting.forEach(function (f) {
                                    if (f.item.slug !== row.slug) return;
                                    f.progress = row.progress;
                                    if (row.status === 'ready') f.status = 'ready';
                                    else if (row.status === 'failed') { f.status = 'error'; f.error = t('Conversion failed.'); }
                                    else f.status = row.status;
                                });
                            });
                        } catch (e) {}
                        self.pollTimer = setTimeout(tick, 3000);
                    };
                    this.pollTimer = setTimeout(tick, 1500);
                },

                barPct: function (f) {
                    if (f.status === 'queued') return 2;
                    if (f.status === 'processing') return Math.max(2, f.progress);
                    return f.size ? (f.sent / f.size) * 100 : 0;
                },

                statusLine: function (f) {
                    var size = fmtBytes(f.size);
                    switch (f.status) {
                        case 'waiting': return size + ' · ' + t('waiting');
                        case 'starting': return size + ' · ' + t('preparing…');
                        case 'uploading': {
                            var pct = Math.floor((f.sent / f.size) * 100);
                            var eta = f.speed ? fmtEta((f.size - f.sent) / f.speed) : '';
                            return t('Uploading {pct}% · {sent} of {size}', { pct: pct, sent: fmtBytes(f.sent), size: size })
                                + (f.speed ? ' · ' + fmtBytes(f.speed) + '/s' : '') + (eta ? ' · ' + t('{eta} left', { eta: eta }) : '');
                        }
                        case 'retrying': return f.error + ' (' + t('{pct}% sent', { pct: Math.floor((f.sent / f.size) * 100) }) + ')';
                        case 'queued': return t('Uploaded · waiting to convert');
                        case 'processing': return t('Uploaded · converting {pct}%', { pct: Math.floor(f.progress) });
                        case 'ready': return t('Ready to watch');
                        case 'duplicate': return t('This video is already in LocalTube');
                        case 'error': return f.error || t('Error');
                    }
                    return '';
                },

                summary: function () {
                    var done = this.files.filter(function (f) { return ['queued', 'processing', 'ready', 'duplicate'].indexOf(f.status) !== -1; }).length;
                    return t('{done} of {total} uploaded', { done: done, total: this.files.length });
                },

                /* Keeps the phone screen on during the upload (when supported) */
                lockScreen: async function () {
                    try {
                        if ('wakeLock' in navigator && !this.wakeLock) {
                            this.wakeLock = await navigator.wakeLock.request('screen');
                        }
                    } catch (e) {}
                },
                releaseScreen: function () {
                    if (this.wakeLock) { this.wakeLock.release().catch(function () {}); this.wakeLock = null; }
                },

                init: function () {
                    var self = this;
                    // when coming back to the tab, renew the wake lock and wake waiting uploads
                    document.addEventListener('visibilitychange', function () {
                        if (document.visibilityState === 'visible' && self.busy) {
                            self.wakeLock = null;
                            self.lockScreen();
                            // the connection from before the background may be dead: restart the part now
                            if (self.kick) self.kick();
                            if (self.ctrl) self.ctrl.abort();
                            if (self.wake) self.wake();
                        }
                    });
                    window.addEventListener('beforeunload', function (e) {
                        if (self.busy) { e.preventDefault(); e.returnValue = ''; }
                    });
                },
            };
        });
    });

    /* Forms with data-confirm ask for confirmation before submitting (delete, delete forever...) */
    document.addEventListener('submit', function (e) {
        var form = e.target;
        var msg = form && form.getAttribute && form.getAttribute('data-confirm');
        if (msg && !window.confirm(msg)) e.preventDefault();
    }, true);

    /* Red "watched" bar on thumbnails */
    function paintWatched(root) {
        (root || document).querySelectorAll('[data-slug][data-duration]').forEach(function (el) {
            var dur = parseFloat(el.getAttribute('data-duration'));
            var pos = parseFloat(store.get('lt-pos:' + el.getAttribute('data-slug')) || '0');
            if (!dur || !pos || el.querySelector('.watched-bar')) return;
            var bar = document.createElement('div');
            bar.className = 'watched-bar';
            bar.style.width = Math.min(100, (pos / dur) * 100) + '%';
            el.appendChild(bar);
        });
    }

    /* The "Original" button only shows if the device plays HEVC (iPhone, Mac, some PCs) */
    function showHevcButtons() {
        var v = document.createElement('video');
        var ok = v.canPlayType && (v.canPlayType('video/mp4; codecs="hvc1"') || v.canPlayType('video/mp4; codecs="hvc1.2.4.L153.B0"'));
        if (ok) document.querySelectorAll('[data-needs-hevc]').forEach(function (el) { el.classList.remove('hidden'); el.classList.add('inline-flex'); });
    }

    var PLYR_PT = {
                restart: 'Recomeçar', rewind: 'Voltar {seektime}s', play: 'Reproduzir', pause: 'Pausar',
                fastForward: 'Avançar {seektime}s', seek: 'Buscar', seekLabel: '{currentTime} de {duration}',
                played: 'Reproduzido', buffered: 'Carregado', currentTime: 'Tempo atual', duration: 'Duração',
                volume: 'Volume', mute: 'Sem som', unmute: 'Com som', enableCaptions: 'Ativar legendas',
                disableCaptions: 'Desativar legendas', download: 'Baixar', enterFullscreen: 'Tela cheia',
                exitFullscreen: 'Sair da tela cheia', frameTitle: 'Player de {title}', captions: 'Legendas',
                settings: 'Configurações', pip: 'Picture-in-picture', menuBack: 'Voltar', speed: 'Velocidade',
                normal: 'Normal', quality: 'Qualidade', loop: 'Repetir', start: 'Início', end: 'Fim',
                all: 'Tudo', reset: 'Redefinir', disabled: 'Desativado', enabled: 'Ativado',
    };

    /* Player */
    function initPlayer() {
        var video = document.getElementById('player');
        if (!video || !window.Plyr) return;
        var slug = video.getAttribute('data-slug');
        var key = 'lt-pos:' + slug;
        var touch = window.matchMedia('(pointer: coarse)').matches;
        var controls = touch
            ? ['play-large', 'play', 'progress', 'current-time', 'mute', 'settings', 'pip', 'airplay', 'fullscreen']
            : ['play-large', 'play', 'progress', 'current-time', 'duration', 'mute', 'volume', 'settings', 'pip', 'airplay', 'fullscreen'];
        var player = new window.Plyr(video, {
            iconUrl: video.getAttribute('data-icon-url'),
            blankVideo: '',
            controls: controls,
            settings: ['speed'],
            speed: { selected: 1, options: [0.5, 0.75, 1, 1.25, 1.5, 2] },
            keyboard: { focused: true, global: true },
            tooltips: { controls: false, seek: true },
            fullscreen: { enabled: true, fallback: true, iosNative: true },
            invertTime: false,
            i18n: LANG.indexOf('pt') === 0 ? PLYR_PT : {},
        });

        // continue where it stopped
        var saved = parseFloat(store.get(key) || '0');
        var resume = function () {
            if (saved > 5 && player.duration && saved < player.duration - 5) player.currentTime = saved;
        };
        // the browser may have read the metadata before Plyr started listening
        if (video.readyState >= 1) resume();
        else player.once('loadedmetadata', resume);
        var lastSave = 0;
        player.on('timeupdate', function () {
            var now = Date.now();
            if (now - lastSave < 2000) return;
            lastSave = now;
            if (player.duration && player.currentTime > player.duration - 3) store.del(key);
            else if (player.currentTime > 2) store.set(key, String(Math.floor(player.currentTime)));
        });
        player.on('ended', function () { store.del(key); });

        // count a view after a few seconds of watching
        var counted = false;
        var watched = 0;
        var last = null;
        player.on('timeupdate', function () {
            if (counted) return;
            var t = player.currentTime;
            if (last !== null && t > last && t - last < 2) watched += t - last;
            last = t;
            if (watched >= Math.min(5, (player.duration || 10) * 0.5)) {
                counted = true;
                fetch(video.getAttribute('data-viewed-url'), { method: 'POST', headers: { Accept: 'application/json' } }).catch(function () {});
            }
        });
        window.ltPlayer = player;
    }

    document.addEventListener('DOMContentLoaded', function () {
        paintWatched();
        showHevcButtons();
        initPlayer();
    });

    /* Pieces loaded by HTMX (conversion progress, "More videos") */
    document.addEventListener('htmx:load', function (e) { paintWatched(e.target); });
})();
