'use strict';

(() => {
  const $ = (id) => document.getElementById(id);
  const COLS = 32;
  const ROWS = 6;

  let keepAfterSave = 120; // seconds, from /api/status
  let ready = true;
  let video = null; // the video on screen
  let job = null; // the download on screen
  let looking = null; // the look-up in flight
  let stream = null;
  let timer = 0;
  let choice = { format: 'mp4', mp4: 0, mp3: '192' }; // remembered between downloads, never stored

  const active = (j) => !!j && (j.state === 'queued' || j.state === 'running');
  const offline = { message: 'Bobbin is not answering.', hint: 'Check that it is still running, then try again.' };

  async function api(method, path, body, signal) {
    const init = { method, signal, headers: {} };
    if (method !== 'GET') init.headers['Content-Type'] = 'application/json';
    if (body) init.body = JSON.stringify(body);
    let res;
    try {
      res = await fetch(path, init);
    } catch {
      throw { problem: offline, status: 0 };
    }
    if (res.status === 204) return null;
    const data = await res.json().catch(() => null);
    if (res.ok && data) return data;
    throw {
      status: res.status,
      problem: (data && data.error) || { message: 'Bobbin sent an answer the page could not read.', hint: 'Reload the page and try again.' },
    };
  }

  // Text helpers.

  function clock(seconds) {
    const two = (n) => String(n).padStart(2, '0');
    const h = Math.floor(seconds / 3600);
    const m = Math.floor(seconds / 60) % 60;
    return (h ? h + ':' + two(m) : m) + ':' + two(seconds % 60);
  }

  function bytes(n) {
    if (n >= 1e9) return (n / 1e9).toFixed(1) + ' GB';
    if (n >= 1e6) return (n / 1e6).toFixed(n < 1e7 ? 1 : 0) + ' MB';
    return Math.max(1, Math.round(n / 1e3)) + ' KB';
  }

  function timeLeft(s) {
    if (s < 60) return 'about ' + (s > 10 ? Math.round(s / 5) * 5 : s) + (s === 1 ? ' second left' : ' seconds left');
    const m = Math.round(s / 60);
    return 'about ' + m + (m === 1 ? ' minute left' : ' minutes left');
  }

  const minutes = (s) => (s < 90 ? 'a minute' : Math.round(s / 60) + ' minutes');

  function stageName(j) {
    switch (j.stage) {
      case 'video': return 'Downloading video';
      case 'audio': return 'Downloading audio';
      case 'joining': return 'Joining video and audio';
      case 'converting': return 'Converting to MP3';
      case 'finishing': return j.format === 'mp3' ? 'Adding title and cover' : 'Adding the title';
      default: return 'Checking the video';
    }
  }

  let said = '';
  function announce(text) {
    if (text === said) return;
    said = text;
    $('announce').textContent = text;
  }

  // The field of squares. Columns fill in turn, up then down, like thread winding.

  function squares(field) {
    const cells = [];
    for (let r = 0; r < ROWS; r++) {
      for (let c = 0; c < COLS; c++) {
        const cell = document.createElement('i');
        cell.style.setProperty('--c', c);
        cell.order = c * ROWS + (c % 2 ? r : ROWS - 1 - r);
        if ((c * 7 + r * 13) % 11 < 2) cell.className = 'deep';
        cells.push(cell);
        field.append(cell);
      }
    }
    // mode is '', 'waiting' (nothing to measure yet) or 'stopped'.
    return (percent, mode) => {
      const lit = Math.round((percent / 100) * cells.length);
      for (const cell of cells) {
        cell.classList.toggle('on', cell.order < lit);
        cell.classList.toggle('edge', !mode && percent < 100 && cell.order === lit - 1);
      }
      field.classList.toggle('waiting', mode === 'waiting');
      field.classList.toggle('stopped', mode === 'stopped');
      if (mode === 'waiting') field.removeAttribute('aria-valuenow');
      else field.setAttribute('aria-valuenow', Math.floor(percent));
    };
  }

  const paint = squares($('field'));
  const paintSetup = squares($('prepare-field'));

  // Views.

  function panel(name) {
    $('options').hidden = name !== 'options';
    $('job').hidden = name !== 'job';
    $('job-problem').hidden = name !== 'problem';
  }

  function progressPanel(o) {
    panel('job');
    paint(o.percent || 0, o.mode || '');
    $('percent').textContent = o.number || '';
    $('stage').textContent = o.stage;
    $('rate').textContent = o.rate || '';
    $('stages').hidden = !o.steps;
    $('ready').hidden = !o.file;
    $('cancel').hidden = !o.cancel;
    $('cancel').disabled = false;
    $('save').hidden = !o.file;
    $('again').hidden = !o.again;
    $('delete').hidden = !o.file;
  }

  function showProblem(box, p, label, action, focus = true) {
    const node = $('problem-template').content.firstElementChild.cloneNode(true);
    node.querySelector('h2').textContent = p.message;
    node.querySelector('p').textContent = p.hint || '';
    const details = node.querySelector('details');
    if (p.details) details.querySelector('pre').textContent = p.details;
    else details.remove();
    const button = node.querySelector('button');
    if (label) {
      button.textContent = label;
      button.addEventListener('click', action);
    } else button.remove();
    box.replaceChildren(node);
    box.hidden = false;
    if (focus) node.querySelector('h2').focus();
  }

  function showPreview(v) {
    $('work').hidden = false;
    document.querySelector('.preview').hidden = false;
    document.querySelector('.preview').classList.toggle('loading', !v);
    $('title').textContent = v ? v.title : '';
    $('title').title = v ? v.title : '';
    if (v) $('title').removeAttribute('aria-hidden');
    else $('title').setAttribute('aria-hidden', 'true');
    $('channel').textContent = (v && v.channel) || '';
    $('length').textContent = v && v.duration ? clock(v.duration) : '';
    const img = $('thumb');
    const src = v && v.thumbnail;
    if (!src) {
      img.hidden = true;
      img.removeAttribute('src');
    } else if (img.getAttribute('src') !== src) {
      img.hidden = false;
      img.src = src;
    }
  }

  const checked = (name) => document.querySelector('input[name="' + name + '"]:checked').value;

  function showOptions(message) {
    if (!video || !video.mp4 && !video.audio) return clear();
    panel('options');
    const has = { mp4: !!(video.mp4 && video.mp4.length), mp3: !!video.audio };
    for (const radio of document.getElementsByName('format')) {
      radio.disabled = !has[radio.value];
      radio.checked = radio.value === (has[choice.format] ? choice.format : has.mp4 ? 'mp4' : 'mp3');
    }
    $('download').disabled = !ready;
    showQualities();
    if (message) announce(message);
  }

  function showQualities() {
    const format = checked('format');
    let list;
    let picked;
    if (format === 'mp4') {
      list = video.mp4.map((c) => ({ value: String(c.q), label: c.label, size: c.size }));
      // H.264 up to 1080p plays nearly everywhere, so it is the starting choice.
      const best = video.mp4.find((c) => c.q === choice.mp4)
        || video.mp4.find((c) => c.codec === 'h264' && c.q <= 1080)
        || video.mp4.find((c) => c.q <= 1080)
        || video.mp4[video.mp4.length - 1];
      picked = String(best.q);
    } else {
      list = ['best', '320', '192', '128'].map((value) => ({
        value,
        label: value === 'best' ? 'Best' : value + ' kbps',
        size: (value === 'best' ? 245 : Number(value)) * 125 * video.duration,
      }));
      picked = choice.mp3;
    }
    $('qualities').replaceChildren(...list.map((q) => {
      const label = document.createElement('label');
      const input = document.createElement('input');
      input.type = 'radio';
      input.name = 'quality';
      input.value = q.value;
      input.checked = q.value === picked;
      const text = document.createElement('span');
      const name = document.createElement('b');
      name.textContent = q.label;
      const size = document.createElement('small');
      size.textContent = q.size ? 'about ' + bytes(q.size) : 'size unknown';
      text.append(name, size);
      label.append(input, text);
      return label;
    }));
    describeQuality();
  }

  function describeQuality() {
    if (checked('format') === 'mp3') {
      $('quality-note').textContent = 'YouTube’s sound is usually 130 to 160 kbps. A higher number makes a bigger file, not better sound.';
      return;
    }
    const c = video.mp4.find((q) => String(q.q) === checked('quality'));
    const sound = { aac: 'AAC sound', opus: 'Opus sound', none: 'no sound' }[c.audioCodec] || 'its original sound';
    let text = 'H.264 video with ' + sound + '.';
    if (c.codec === 'h264' && c.audioCodec === 'aac') text += ' Plays on almost everything.';
    else if (c.codec === 'vp9') text = 'VP9 video with ' + sound + '. Some older phones, TVs and editing apps cannot open it.';
    else if (c.codec === 'av1') text = 'AV1 video with ' + sound + '. Many older devices and editing apps cannot open it.';
    else if (c.codec !== 'h264') text = 'This keeps the format the site sends, which some players cannot open.';
    if (c.audioCodec === 'opus') text += ' Some players stay silent with Opus sound in an MP4.';
    const wide = video.mp4.find((q) => q.codec === 'h264' && q.audioCodec === 'aac');
    if (wide && (c.codec !== 'h264' || c.audioCodec !== 'aac')) text += ' For the widest support choose ' + wide.label + '.';
    $('quality-note').textContent = text;
  }

  // Back to an empty screen with the link box ready.
  function clear() {
    forget();
    video = null;
    $('work').hidden = true;
    lock(false);
    $('url').focus();
  }

  function lock(on) {
    $('url').disabled = on || !ready;
    $('find-button').disabled = on || !ready;
  }

  function forget() {
    stopFollowing();
    job = null;
    if (location.hash) history.replaceState(null, '', location.pathname + location.search);
  }

  function linkNote(text) {
    $('url-note').textContent = text;
  }

  // Looking a video up.

  async function lookup() {
    const url = $('url').value.trim();
    if (!ready || active(job) || (looking && looking.url === url)) return;
    if (!url) {
      linkNote('Paste a video link first.');
      $('url').setAttribute('aria-invalid', 'true');
      $('url').focus();
      return;
    }
    if (looking) looking.abort();
    const control = (looking = new AbortController());
    control.url = url;
    forget();
    video = null;
    linkNote('');
    $('url').removeAttribute('aria-invalid');
    $('find-problem').hidden = true;
    showPreview(null);
    progressPanel({ mode: 'waiting', stage: 'Looking up the video', cancel: true });
    announce('Looking up the video');
    const slow = setTimeout(() => {
      $('rate').textContent = 'YouTube can be slow to answer. Still trying.';
    }, 8000);
    try {
      const found = await api('POST', '/api/lookup', { url }, control.signal);
      if (control !== looking) return;
      video = found;
      showPreview(video);
      showOptions('Found ' + video.title + '. Choose a format and quality.');
      if (/[?&]list=/.test(url)) linkNote('This link is part of a playlist. Bobbin takes only this one video.');
    } catch (e) {
      if (control !== looking || control.signal.aborted) return;
      $('work').hidden = true;
      $('url').setAttribute('aria-invalid', 'true');
      showProblem($('find-problem'), e.problem || offline, 'Try again', lookup);
    } finally {
      clearTimeout(slow);
      if (control === looking) looking = null;
    }
  }

  // Downloading.

  async function start() {
    const format = checked('format');
    const quality = checked('quality');
    $('download').disabled = true;
    try {
      const j = await api('POST', '/api/jobs', { url: video.url, format, quality });
      linkNote('');
      $('find-problem').hidden = true;
      history.replaceState(null, '', '#job=' + j.id);
      follow(j);
      if (!$('cancel').hidden) $('cancel').focus();
    } catch (e) {
      panel('problem');
      showProblem($('job-problem'), e.problem || offline, 'Back to the choices', () => {
        showOptions();
        $('download').focus();
      });
    }
  }

  function stopFollowing() {
    clearTimeout(timer);
    if (stream) stream.close();
    stream = null;
  }

  function follow(j) {
    stopFollowing();
    render(j);
    if (!active(j)) return;
    stream = new EventSource('/api/jobs/' + j.id + '/events');
    stream.onmessage = (event) => {
      const next = JSON.parse(event.data);
      if (!active(next)) stopFollowing();
      render(next);
    };
    // The browser would retry by itself, but asking first also covers a job that is gone.
    stream.onerror = () => {
      stopFollowing();
      $('rate').textContent = 'Lost the connection to Bobbin. Trying again.';
      announce('Lost the connection to Bobbin. Trying again.');
      timer = setTimeout(() => check(j.id), 1500);
    };
  }

  async function check(id) {
    clearTimeout(timer);
    if (!job || job.id !== id) return;
    try {
      const j = await api('GET', '/api/jobs/' + id);
      if (!job || job.id !== id) return;
      if (active(j)) follow(j);
      else render(j);
    } catch (e) {
      if (!job || job.id !== id) return;
      if (e.status === 404) return gone();
      $('rate').textContent = 'Lost the connection to Bobbin. Trying again.';
      timer = setTimeout(() => check(id), 3000);
    }
  }

  function gone() {
    forget();
    lock(false);
    $('work').hidden = true;
    showProblem($('find-problem'), {
      message: 'Bobbin no longer has that download.',
      hint: 'It was deleted, or Bobbin was restarted. Look the link up and start it again.',
    });
  }

  function render(j) {
    const before = job && job.id === j.id ? job.state : '';
    const wasActive = before === 'queued' || before === 'running';
    job = j;
    clearTimeout(timer);
    if (j.video && (!video || video.id !== j.video.id || !video.mp4)) {
      video = j.video;
      if (!$('url').value) $('url').value = video.url;
      showPreview(video);
    } else {
      showPreview(video);
    }
    lock(active(j));
    // A finished job that never got as far as a preview must not leave the loading shapes up.
    document.querySelector('.preview').hidden = !video && !active(j);

    switch (j.state) {
      case 'queued': {
        const ahead = j.position - 1;
        progressPanel({
          mode: 'waiting', stage: 'Waiting for a turn', cancel: true,
          rate: ahead > 0 ? (ahead === 1 ? '1 download is' : ahead + ' downloads are') + ' ahead of this one.' : 'This one is next.',
        });
        announce('Waiting for a turn');
        break;
      }
      case 'running': {
        const percent = j.percent;
        const rate = [];
        if (j.speed > 0) rate.push(bytes(j.speed) + '/s');
        if (j.eta > 0) rate.push(timeLeft(j.eta));
        const waiting = percent <= 0;
        progressPanel({
          percent, mode: waiting ? 'waiting' : '', number: waiting ? '' : Math.floor(percent) + '%',
          stage: stageName(j), rate: rate.join(', '), steps: true, cancel: true,
        });
        showSteps(j);
        const quarter = Math.floor(percent / 25) * 25;
        announce(stageName(j) + (quarter ? ', ' + quarter + ' percent' : ''));
        break;
      }
      case 'done': {
        const name = j.file.name;
        progressPanel({
          percent: 100, number: '100%', stage: 'Ready to save', file: true, again: true,
          rate: j.expiresIn > keepAfterSave + 5
            ? 'Bobbin keeps it for ' + minutes(j.expiresIn) + ', or ' + minutes(keepAfterSave) + ' after you save it.'
            : 'Bobbin deletes its copy in ' + minutes(j.expiresIn) + '.',
        });
        $('ready').textContent = name + ', ' + bytes(j.file.size);
        $('save').href = '/api/jobs/' + j.id + '/file';
        $('save').setAttribute('download', name);
        announce('Ready to save: ' + name);
        if (wasActive) $('save').focus();
        timer = setTimeout(() => check(j.id), Math.min(j.expiresIn + 1, 10) * 1000);
        break;
      }
      case 'expired':
        progressPanel({ mode: 'stopped', stage: 'File deleted', rate: 'Bobbin deleted this file to keep your disk clear. Download it again if you still need it.', again: true });
        announce('Bobbin deleted the file.');
        break;
      case 'cancelled':
        forget();
        lock(false);
        showOptions('Download cancelled.');
        if (wasActive) $('download').focus();
        break;
      case 'error':
        if (before === 'error') break;
        panel('problem');
        showProblem($('job-problem'), j.error, 'Try again', retry);
        break;
    }
  }

  function showSteps(j) {
    const steps = j.format === 'mp3' ? [['audio', 'Audio'], ['converting', 'Convert']] : [['video', 'Video'], ['audio', 'Audio'], ['joining', 'Join']];
    let now = steps.findIndex(([key]) => key === j.stage);
    if (j.stage === 'finishing') now = steps.length;
    $('stages').replaceChildren(...steps.map(([, name], i) => {
      const li = document.createElement('li');
      li.textContent = name;
      if (i < now) li.className = 'done';
      if (i === now) {
        li.className = 'now';
        li.setAttribute('aria-current', 'step');
      }
      return li;
    }));
  }

  function retry() {
    const url = video && video.url;
    const known = video && video.mp4 !== undefined;
    forget();
    if (known) {
      showOptions();
      $('download').focus();
    } else {
      if (url) $('url').value = url;
      lookup();
    }
  }

  // Events.

  $('find').addEventListener('submit', (e) => {
    e.preventDefault();
    lookup();
  });
  $('url').addEventListener('paste', () => {
    setTimeout(() => {
      if (/youtu/i.test($('url').value)) lookup();
    }, 0);
  });
  $('url').addEventListener('input', () => {
    $('url').removeAttribute('aria-invalid');
    linkNote('');
  });

  $('options').addEventListener('submit', (e) => {
    e.preventDefault();
    start();
  });
  $('options').addEventListener('change', (e) => {
    if (e.target.name === 'format') {
      choice.format = e.target.value;
      showQualities();
    } else if (e.target.name === 'quality') {
      if (checked('format') === 'mp4') choice.mp4 = Number(e.target.value);
      else choice.mp3 = e.target.value;
      describeQuality();
    }
  });

  $('cancel').addEventListener('click', async () => {
    if (looking) {
      looking.abort();
      looking = null;
      announce('Look-up cancelled.');
      clear();
      return;
    }
    if (!job) return;
    $('cancel').disabled = true;
    const id = job.id;
    try {
      const j = await api('POST', '/api/jobs/' + id + '/cancel');
      if (job && job.id === id) {
        stopFollowing();
        render(j);
      }
    } catch (e) {
      if (e.status === 404) return gone();
      $('cancel').disabled = false;
      $('rate').textContent = 'Could not cancel. ' + (e.problem || offline).message;
    }
  });

  $('again').addEventListener('click', () => {
    forget();
    showOptions();
    $('download').focus();
  });

  $('delete').addEventListener('click', async () => {
    try {
      await api('DELETE', '/api/jobs/' + job.id);
    } catch (e) {
      if (e.status !== 404) {
        $('rate').textContent = 'Could not delete the copy. ' + (e.problem || offline).message;
        return;
      }
    }
    forget();
    showOptions('Bobbin deleted its copy.');
    $('download').focus();
  });

  // Saving shortens how long the file is kept, so look again shortly after.
  $('save').addEventListener('click', () => {
    const id = job.id;
    clearTimeout(timer);
    timer = setTimeout(() => check(id), 2000);
  });

  $('thumb').addEventListener('error', () => {
    $('thumb').hidden = true;
  });

  // Getting ready. On Windows, the first start fetches the programs Bobbin works with.

  const partStates = { waiting: 'Waiting', downloading: 'Downloading', unpacking: 'Unpacking', ready: 'Ready' };

  function showSetup(s) {
    const fetching = s.state === 'fetching';
    $('prepare').hidden = !fetching;
    $('find').hidden = fetching;
    if (!fetching) return;
    const whole = s.items.every((it) => it.state === 'ready');
    const moving = s.got > 0;
    paintSetup(s.percent, moving ? '' : 'waiting');
    $('prepare-percent').textContent = moving ? s.percent + '%' : '';
    $('prepare-stage').textContent = whole ? 'Trying them out' : moving ? Math.round(s.got / 1e6) + ' of ' + Math.round(s.total / 1e6) + ' MB' : 'Connecting to GitHub';
    $('parts').replaceChildren(...s.items.map((it) => {
      const li = document.createElement('li');
      li.className = it.state === 'ready' ? 'done' : it.state === 'waiting' ? '' : 'now';
      for (const [tag, text] of [['b', it.name], ['span', it.task], ['small', partStates[it.state]]]) {
        const node = document.createElement(tag);
        node.textContent = text;
        li.append(node);
      }
      return li;
    }));
    announce('Getting Bobbin ready, ' + Math.floor(s.percent / 25) * 25 + ' percent');
  }

  // Resolves once Bobbin has its programs, or cannot get them.
  async function prepare() {
    const slow = setTimeout(() => linkNote('Bobbin is starting. The first time can take a minute.'), 700);
    let waited = false;
    for (;;) {
      const status = await api('GET', '/api/status');
      const state = status.setup.state;
      keepAfterSave = status.keepSave;
      ready = status.ready;
      showSetup(status.setup);
      lock(false);
      if (state === 'checking' || state === 'fetching') {
        waited = waited || state === 'fetching';
        await new Promise((done) => setTimeout(done, state === 'checking' ? 250 : 500));
        continue;
      }
      clearTimeout(slow);
      linkNote('');
      const problems = status.setup.error ? [status.setup.error] : status.problems;
      $('setup').replaceChildren(...problems.map(() => document.createElement('div')));
      $('setup').hidden = !problems.length;
      problems.forEach((p, i) => {
        const again = p === status.setup.error;
        showProblem($('setup').children[i], p, again ? 'Try again' : '', again ? retrySetup : null, waited);
      });
      if (waited && !problems.length) {
        announce('Bobbin is ready. Paste a video link.');
        $('url').focus();
      }
      return;
    }
  }

  async function retrySetup() {
    $('setup').hidden = true;
    try {
      await api('POST', '/api/setup', {});
      await prepare();
    } catch (e) {
      lost(e);
    }
  }

  function lost(e) {
    $('prepare').hidden = true;
    $('find').hidden = false;
    linkNote('');
    showProblem($('find-problem'), e.problem || offline, 'Reload', () => location.reload(), false);
  }

  async function init() {
    try {
      await prepare();
    } catch (e) {
      return lost(e);
    }
    const id = (location.hash.match(/^#job=([0-9a-f]{32})$/) || [])[1];
    if (!id) return;
    job = { id, state: '' };
    try {
      const j = await api('GET', '/api/jobs/' + id);
      job = null;
      follow(j);
    } catch (e) {
      if (e.status === 404) gone();
    }
  }

  init();
})();
