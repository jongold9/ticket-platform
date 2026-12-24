// The token comes in the fragment (#token), which browsers never send to a server or a log.
if (location.hash.length > 1) {
  sessionStorage.token = location.hash.slice(1);
  history.replaceState(null, '', location.pathname);
}
const $ = id => document.getElementById(id);
const say = text => { $('status').textContent = text; };
const sleep = ms => new Promise(done => setTimeout(done, ms));

// All requests are idempotent, so after a lost answer or a 503 the same one is simply sent again.
async function call(method, path, body) {
  for (let attempt = 0; ; attempt++) {
    let response, data;
    try {
      response = await fetch(path, {
        method, body: body && JSON.stringify(body),
        // Shared answers are asked for without the token, or a CDN would not share them.
        headers: sessionStorage.token && !path.endsWith('/state') ? { Authorization: `Bearer ${sessionStorage.token}` } : {},
      });
      data = await response.json();
    } catch { /* no connection, or not an answer of the shop */ }
    if (response?.ok && data) return data;
    if (response && response.status < 500) throw Object.assign(new Error(data?.error ?? response.statusText), { status: response.status });
    if (attempt === 5) throw new Error('The shop cannot be reached, please try again later');
    await sleep(500 * 2 ** attempt * (0.5 + Math.random()));
  }
}

const guard = f => async () => { try { await f(); } catch (error) { say(error.message); } };
const time = text => new Date(text).toLocaleTimeString();
const between = (low, x, high) => Math.min(Math.max(x, low), high);

async function enter(event) {
  $('events').hidden = true;
  const place = `events/${event.id}/queue`, shared = `events/${event.id}/state`;
  let { rank } = await call('PUT', place);
  let state = await call('GET', shared);

  // The draw. A random pause keeps a million buyers from asking in the same second.
  const pause = Math.random();
  while (rank === null) {
    say(`You are in the waiting room. Places are drawn at ${time(state.draw_at)}, being early gives no advantage.`);
    const left = (Date.parse(state.draw_at) - Date.parse(state.now)) / 1000 + pause * state.spread_seconds;
    await sleep(1000 * between(state.poll_min_seconds, left, state.poll_max_seconds));
    state = await call('GET', shared);
    if (left <= state.poll_max_seconds) ({ rank } = await call('GET', place));
  }

  // From here on, waiting is only a comparison with a number that is the same for everybody.
  for (;;) {
    const ahead = rank - state.admitted_through - 1;
    if (ahead < 0) break;
    if (state.unsold_seats === 0) return say('Sold out.');
    const opens = (Date.parse(state.sale_starts_at) - Date.parse(state.now)) / 1000;
    say((opens > 0 ? `The sale opens at ${time(state.sale_starts_at)}. ` : '')
      + `${ahead} buyers are ahead of you, ${state.unsold_seats} seats are left. `
      + (ahead > state.unsold_seats ? 'You will probably not get a seat.' : 'Keep this page open.'));
    const expected = Math.max(0, opens) + ahead / state.admit_per_second;
    const wait = between(state.poll_min_seconds, expected / 4, state.poll_max_seconds);
    await sleep(1000 * wait * (0.8 + 0.4 * Math.random()));
    state = await call('GET', shared);
  }
  order(event, shared);
}

function order(event, shared) {
  say('It is your turn.');
  $('order').hidden = false;
  let id = crypto.randomUUID();
  const reset = () => { id = crypto.randomUUID(); $('hold').disabled = $('hold').hidden = $('quantity').disabled = false; $('held').hidden = true; };

  $('hold').onclick = guard(async () => {
    $('hold').disabled = $('quantity').disabled = true;
    try {
      for (;;) {
        const state = await call('GET', shared);
        if (state.unsold_seats === 0) throw new Error('Sold out.');
        if (state.free_seats > 0) {
          try {
            const held = await call('PUT', `orders/${id}`, { event_id: event.id, quantity: Number($('quantity').value) });
            $('hold').hidden = true;
            $('held').hidden = false;
            return say(`Seats ${held.seats.join(', ')} are yours until ${time(held.expires_at)}.`);
          } catch (error) {
            if (!error.message.includes('other buyers')) throw error;
          }
        }
        say('Other buyers are holding the last seats. Some may become free again, please wait.');
        await sleep(2000 + 2000 * Math.random());
      }
    } catch (error) {
      reset();
      throw error;
    }
  });
  $('pay').onclick = guard(async () => {
    try {
      const paid = await call('POST', `orders/${id}/pay`);
      $('order').hidden = true;
      say(`Paid. Your seats: ${paid.seats.join(', ')}.`);
    } catch (error) {
      if (error.status) reset(); // the hold has expired
      throw error;
    }
  });
  // Closing the page gives the seats back too. Otherwise they would be blocked until the hold expires.
  addEventListener('pagehide', () => {
    if (!$('held').hidden && !$('order').hidden) {
      fetch(`orders/${id}`, { method: 'DELETE', keepalive: true, headers: { Authorization: `Bearer ${sessionStorage.token}` } });
    }
  });
  $('cancel').onclick = guard(async () => {
    await call('DELETE', `orders/${id}`);
    reset();
    say('Cancelled. The seats are free again.');
  });
}

await guard(async () => {
  const events = await call('GET', 'events');
  say(!sessionStorage.token ? 'Open the link with your buyer token to buy.' : events.length ? 'Choose an event.' : 'No events yet.');
  for (const event of events) {
    const row = document.createElement('article');
    const text = document.createElement('p');
    text.textContent = `${event.name}, ${(event.price_cents / 100).toFixed(2)}, ${event.free_seats} seats free`;
    const button = document.createElement('button');
    button.textContent = 'Join the queue';
    button.disabled = !sessionStorage.token;
    button.onclick = guard(() => enter(event));
    row.append(text, button);
    $('events').append(row);
  }
})();
