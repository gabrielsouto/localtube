/*
 * LocalTube: live broadcasts. Broadcasting from the phone's camera, and watching.
 */
(function () {
    'use strict';

    var LANG = (document.documentElement.lang || 'en').toLowerCase();
    var PT = {
        'Allow the camera and the microphone for this site and try again.': 'Libere a câmera e o microfone para este site e tente de novo.',
        'The camera is not available. Close other apps that may be using it.': 'A câmera não está disponível. Feche outros apps que possam estar usando ela.',
        'Could not start the live. Check the Wi-Fi.': 'Não foi possível iniciar a live. Verifique o Wi-Fi.',
        'Your session has expired. Sign in again.': 'Sua sessão expirou. Entre de novo.',
        'The live was ended on the computer.': 'A live foi encerrada pelo computador.',
    };
    var t = function (msg) { return (LANG.indexOf('pt') === 0 && PT[msg]) || msg; };
    var sleep = function (ms) { return new Promise(function (r) { setTimeout(r, ms); }); };

    /* fetch that gives up: without signal a request can hang for minutes */
    var request = function (url, opts, ms) {
        var ctrl = new AbortController();
        var timer = setTimeout(function () { ctrl.abort(); }, ms);
        return fetch(url, Object.assign({ signal: ctrl.signal, headers: { Accept: 'application/json' } }, opts || {}))
            .finally(function () { clearTimeout(timer); });
    };

    /*
     * Broadcasting. The browser records the camera and hands over a piece every second; the pieces
     * wait in a queue and go to the computer in order. A new recording ("part") starts when the
     * camera changes, the phone turns or Safari comes back to the screen. Each piece carries its
     * part and position, so after a failure it is simply sent again.
     */
    document.addEventListener('alpine:init', function () {
        window.Alpine.data('broadcaster', function (config) {
            // kept out of Alpine's reactive state: proxies break media objects
            var stream = null;
            var recorder = null;
            var recording = null; // { part, size, width, height } of the current recorder
            var queue = [];       // { part, offset, blob }
            var pumping = false;
            var part = 1;
            var wakeLock = null;
            var turnTimer = null;

            return {
                secure: window.isSecureContext,
                supported: !!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia && window.MediaRecorder),
                state: 'idle', // idle | preview | live | ending | ended
                active: config.active,
                title: '',
                error: '',
                facing: 'environment',
                muted: false,
                opening: false,
                offline: false,
                viewers: 0,
                clock: '0:00',
                comments: '',
                recorded: true,
                slug: '',
                startedAt: 0,

                init: function () {
                    var self = this;
                    document.addEventListener('visibilitychange', function () {
                        if (document.visibilityState !== 'visible') return;
                        // iPhones stop the camera when Safari leaves the screen
                        if (self.state === 'live' || self.state === 'preview') self.reopen();
                    });
                    window.addEventListener('beforeunload', function (e) {
                        if (self.state === 'live' || self.state === 'ending') { e.preventDefault(); e.returnValue = ''; }
                    });
                    this.$refs.camera.addEventListener('resize', function () { self.turned(); });
                    setInterval(function () { self.tick(); }, 1000);
                    setInterval(function () { self.loadComments(); }, 4000);
                },

                watchLink: function () { return config.watchUrl + this.slug; },

                openCamera: async function () {
                    this.opening = true;
                    this.error = '';
                    this.closeCamera();
                    var video = { facingMode: this.facing, width: { ideal: 1920 }, height: { ideal: 1080 }, frameRate: { ideal: 30 } };
                    try {
                        stream = await navigator.mediaDevices.getUserMedia({ video: video, audio: true });
                    } catch (e) {
                        this.error = e && e.name === 'NotAllowedError'
                            ? t('Allow the camera and the microphone for this site and try again.')
                            : t('The camera is not available. Close other apps that may be using it.');
                        return false;
                    } finally {
                        this.opening = false;
                    }
                    var self = this;
                    var muted = this.muted;
                    var mine = stream;
                    stream.getAudioTracks().forEach(function (tr) { tr.enabled = !muted; });
                    stream.getTracks().forEach(function (tr) {
                        // a phone call, for example, takes the camera away
                        tr.addEventListener('ended', function () {
                            if (stream === mine && self.state === 'live' && document.visibilityState === 'visible') self.reopen();
                        });
                    });
                    this.$refs.camera.srcObject = stream;
                    this.$refs.camera.play().catch(function () {});
                    return true;
                },

                closeCamera: function () {
                    if (!stream) return;
                    var old = stream;
                    stream = null;
                    old.getTracks().forEach(function (tr) { tr.stop(); });
                    this.$refs.camera.srcObject = null;
                },

                preview: async function () {
                    if (await this.openCamera()) { this.state = 'preview'; this.lockScreen(); }
                },

                close: function () {
                    this.closeCamera();
                    this.unlockScreen();
                    this.state = 'idle';
                    this.error = '';
                },

                start: async function () {
                    if (this.opening) return;
                    this.opening = true;
                    this.error = '';
                    try {
                        var r = await request(config.apiUrl, { method: 'POST', body: new URLSearchParams({ title: this.title }) }, 15000);
                        var d = await r.json().catch(function () { return {}; });
                        if (!r.ok) { this.error = d.error || t('Could not start the live. Check the Wi-Fi.'); return; }
                        this.begin(d);
                    } catch (e) {
                        this.error = t('Could not start the live. Check the Wi-Fi.');
                    } finally {
                        this.opening = false;
                    }
                },

                resume: async function () {
                    if (await this.openCamera()) this.begin(this.active);
                },

                begin: function (live) {
                    this.slug = live.slug;
                    this.title = live.title;
                    this.startedAt = live.started;
                    this.active = null;
                    part = live.part;
                    queue = [];
                    this.state = 'live';
                    this.record();
                    this.lockScreen();
                },

                /* Starts a new recording of the camera */
                record: function () {
                    if (!stream) return;
                    var self = this;
                    var type = ['video/mp4', 'video/webm;codecs=h264,opus', 'video/webm'].find(function (m) {
                        return window.MediaRecorder.isTypeSupported(m);
                    });
                    // MP4 pieces come out at each key frame: one a second keeps the delay short
                    var opts = { videoBitsPerSecond: 6000000, audioBitsPerSecond: 128000, videoKeyFrameIntervalDuration: 1000 };
                    if (type) opts.mimeType = type;
                    var cam = this.$refs.camera;
                    var rec = { part: part++, size: 0, width: cam.videoWidth, height: cam.videoHeight };
                    var mr = new window.MediaRecorder(stream, opts);
                    mr.ondataavailable = function (e) {
                        if (!e.data || !e.data.size) return;
                        queue.push({ part: rec.part, offset: rec.size, blob: e.data });
                        rec.size += e.data.size;
                        self.pump();
                    };
                    mr.onerror = function () { if (recorder === mr && self.state === 'live') self.reopen(); };
                    recorder = mr;
                    recording = rec;
                    mr.start(1000);
                },

                /* Stops the recording; its last piece goes into the queue */
                stopRecording: function () {
                    var mr = recorder;
                    recorder = null;
                    recording = null;
                    if (!mr || mr.state === 'inactive') return Promise.resolve();
                    return Promise.race([
                        new Promise(function (resolve) { mr.addEventListener('stop', resolve); mr.stop(); }),
                        sleep(3000),
                    ]);
                },

                /* Opens the camera again, in a new part if it was recording */
                reopen: async function () {
                    if (this.opening) return;
                    this.opening = true;
                    await this.stopRecording();
                    var ok = await this.openCamera();
                    if (ok && this.state === 'live') this.record();
                    this.lockScreen();
                },

                flip: async function () {
                    if (this.opening) return;
                    this.facing = this.facing === 'user' ? 'environment' : 'user';
                    await this.reopen();
                },

                /* The phone turned: the picture has another shape, so it needs another recording */
                turned: function () {
                    var self = this;
                    clearTimeout(turnTimer);
                    turnTimer = setTimeout(async function () {
                        var cam = self.$refs.camera;
                        if (self.state !== 'live' || self.opening || !recording || !cam.videoWidth) return;
                        if (!recording.width) { recording.width = cam.videoWidth; recording.height = cam.videoHeight; return; }
                        if (cam.videoWidth === recording.width && cam.videoHeight === recording.height) return;
                        await self.stopRecording();
                        if (self.state === 'live') self.record();
                    }, 400);
                },

                toggleMic: function () {
                    this.muted = !this.muted;
                    var on = !this.muted;
                    if (stream) stream.getAudioTracks().forEach(function (tr) { tr.enabled = on; });
                },

                /* Sends the queue, in order, one request at a time */
                pump: async function () {
                    if (pumping) return;
                    pumping = true;
                    var fails = 0;
                    while (queue.length && (this.state === 'live' || this.state === 'ending')) {
                        // after an interruption, join the pieces that were waiting
                        var first = queue[0];
                        var n = 1;
                        var size = first.blob.size;
                        while (n < queue.length && queue[n].part === first.part && size + queue[n].blob.size < 8e6) size += queue[n++].blob.size;
                        var body = n === 1 ? first.blob : new Blob(queue.slice(0, n).map(function (q) { return q.blob; }));
                        var url = config.apiUrl + '/' + this.slug + '/data?part=' + first.part + '&offset=' + first.offset;
                        var res = null;
                        try {
                            res = await request(url, { method: 'POST', body: body }, 20000);
                        } catch (e) { /* no connection: try again below */ }
                        if (res && res.ok) {
                            queue.splice(0, n);
                            fails = 0;
                            this.offline = false;
                            var d = await res.json().catch(function () { return {}; });
                            if (d.viewers != null) this.viewers = d.viewers;
                            continue;
                        }
                        if (res && (res.status === 410 || res.status === 404)) {
                            this.stopped(t('The live was ended on the computer.'));
                            break;
                        }
                        if (res && (res.status === 401 || res.status === 403)) {
                            this.stopped(t('Your session has expired. Sign in again.'));
                            break;
                        }
                        if (res && res.status === 409) {
                            // LocalTube restarted: what is left of this part can't be used without its beginning
                            var info = await res.json().catch(function () { return {}; });
                            queue = queue.filter(function (q) { return q.part !== first.part; });
                            part = Math.max(part, info.part || 0);
                            if (recording && recording.part === first.part && this.state === 'live') {
                                await this.stopRecording();
                                queue = queue.filter(function (q) { return q.part !== first.part; });
                                this.record();
                            }
                            continue;
                        }
                        fails++;
                        this.offline = fails > 1;
                        await sleep(Math.min(3000, 500 * fails));
                    }
                    pumping = false;
                },

                /* Ends the live, after sending what is still waiting */
                end: async function (question) {
                    if (question && !window.confirm(question)) return;
                    if (this.active) { this.slug = this.active.slug; this.active = null; }
                    this.state = 'ending';
                    await this.stopRecording();
                    this.closeCamera();
                    this.pump();
                    while (queue.length && this.state === 'ending') await sleep(200);
                    while (this.state === 'ending') {
                        try {
                            var r = await request(config.apiUrl + '/' + this.slug + '/end', { method: 'POST' }, 30000);
                            var d = await r.json().catch(function () { return {}; });
                            this.recorded = d.recorded !== false;
                            break;
                        } catch (e) {
                            this.offline = true;
                            await sleep(2000);
                        }
                    }
                    this.state = 'ended';
                    this.unlockScreen();
                },

                /* The computer ended it */
                stopped: function (msg) {
                    queue = [];
                    this.state = 'ended';
                    this.stopRecording();
                    this.closeCamera();
                    this.unlockScreen();
                    this.error = msg;
                },

                tick: function () {
                    if (!this.startedAt) return;
                    var s = Math.max(0, Math.floor((Date.now() - this.startedAt) / 1000));
                    var pad = function (n) { return (n < 10 ? '0' : '') + n; };
                    var h = Math.floor(s / 3600);
                    this.clock = (h ? h + ':' + pad(Math.floor(s % 3600 / 60)) : Math.floor(s / 60)) + ':' + pad(s % 60);
                },

                loadComments: async function () {
                    if (this.state !== 'live' || document.visibilityState !== 'visible') return;
                    try {
                        var r = await request(config.watchUrl + this.slug + '/comments?view=overlay', {}, 4000);
                        if (r.ok) this.comments = await r.text();
                    } catch (e) {}
                },

                /* Keeps the screen on */
                lockScreen: async function () {
                    try {
                        if ('wakeLock' in navigator && (!wakeLock || wakeLock.released)) wakeLock = await navigator.wakeLock.request('screen');
                    } catch (e) {}
                },
                unlockScreen: function () {
                    if (wakeLock) { wakeLock.release().catch(function () {}); wakeLock = null; }
                },
            };
        });
    });

    /*
     * Watching. HLS plays by itself on Apple devices; other browsers use hls.js.
     */
    function initLivePlayer() {
        var box = document.getElementById('live');
        if (!box) return;
        var video = document.getElementById('live-video');
        var src = box.getAttribute('data-src');
        var find = function (name) { return box.querySelector('[data-live-' + name + ']'); };
        var show = function (el, on, display) { el.classList.toggle('hidden', !on); el.classList.toggle(display || 'flex', on); };
        var viewer = Math.random().toString(36).slice(2) + Date.now().toString(36);
        var native = /Apple/.test(navigator.vendor || '') && video.canPlayType('application/vnd.apple.mpegurl');
        var hls = null;
        var attached = false;
        var over = false;

        if (window.Plyr) {
            new window.Plyr(video, {
                iconUrl: video.getAttribute('data-icon-url'),
                blankVideo: '',
                controls: ['play', 'mute', 'volume', 'pip', 'airplay', 'fullscreen'],
                keyboard: { focused: true, global: true },
                fullscreen: { enabled: true, fallback: true, iosNative: true },
                storage: { enabled: false },
            });
        }

        var play = function () {
            var p = video.play();
            if (!p) return;
            p.catch(function (e) {
                // browsers only start by themselves without sound
                if (!e || e.name !== 'NotAllowedError' || video.muted) return;
                video.muted = true;
                video.play().then(function () { show(find('unmute'), true, 'inline-flex'); }).catch(function () {});
            });
        };
        find('unmute').addEventListener('click', function () { video.muted = false; show(find('unmute'), false, 'inline-flex'); });
        video.addEventListener('volumechange', function () { if (!video.muted) show(find('unmute'), false, 'inline-flex'); });
        video.addEventListener('playing', function () { show(find('starting'), false); });

        var attach = function () {
            attached = true;
            if (hls) { hls.destroy(); hls = null; }
            if (!native && window.Hls && window.Hls.isSupported()) {
                hls = new window.Hls({ liveSyncDurationCount: 3, liveMaxLatencyDurationCount: 12, maxLiveSyncPlaybackRate: 1.1, backBufferLength: 60 });
                hls.on(window.Hls.Events.MANIFEST_PARSED, play);
                hls.on(window.Hls.Events.ERROR, function (_, data) {
                    if (!data.fatal || over) return;
                    if (data.type === window.Hls.ErrorTypes.MEDIA_ERROR) hls.recoverMediaError();
                    else setTimeout(function () { if (!over) attach(); }, 2000);
                });
                hls.loadSource(src);
                hls.attachMedia(video);
            } else {
                video.src = src;
                play();
            }
        };
        // after a long pause, continue from what is happening now
        video.addEventListener('play', function () {
            var r = video.seekable;
            if (r.length && r.end(r.length - 1) - video.currentTime > 20) video.currentTime = Math.max(0, r.end(r.length - 1) - 3);
        });

        // count a view after a few seconds of watching
        var watched = 0;
        var last = null;
        var counted = false;
        video.addEventListener('timeupdate', function () {
            var now = video.currentTime;
            if (last !== null && now > last && now - last < 2) watched += now - last;
            last = now;
            if (!counted && watched >= 5) {
                counted = true;
                fetch(video.getAttribute('data-viewed-url'), { method: 'POST' }).catch(function () {});
            }
        });

        var stuck = 0;
        var before = -1;
        var poll = async function () {
            var st = null;
            try {
                var r = await request(box.getAttribute('data-status-url') + '?viewer=' + viewer, {}, 5000);
                if (r.status === 404) st = { live: false };
                else if (r.ok) st = await r.json();
            } catch (e) {}
            if (st && !st.live) {
                // let the last seconds play, then show the recording
                over = true;
                show(find('waiting'), false);
                setTimeout(function () { window.location.reload(); }, attached ? 6000 : 500);
                return;
            }
            if (st) {
                find('viewers').textContent = Math.max(1, st.viewers);
                if (st.ready && !attached) attach();
                show(find('waiting'), st.waiting && attached);
                // the picture stopped although the phone is sending: load the live again
                var frozen = attached && !st.waiting && !video.paused && video.currentTime === before;
                stuck = frozen || (attached && video.error) ? stuck + 1 : 0;
                before = video.currentTime;
                if (stuck >= 4) { stuck = 0; attach(); }
            }
            setTimeout(poll, 3000);
        };
        poll();
    }

    document.addEventListener('DOMContentLoaded', initLivePlayer);
})();
