// The request mix of real use, sent by k6 at a fixed arrival rate.
//
// "bm check load" runs this against the load bench as a second, independent
// measurement beside the built-in generator (internal/loadtest): two tools
// that share no code must tell the same story about the same server. The mix
// and its shares are those of the built-in generator; change both together.
//
//   BASE      the bench's Nginx, e.g. http://nginx:8080/v1
//   RATE      requests per second
//   DURATION  measured seconds, after a warm-up of 3 seconds
//   OUT       a file for the summary (JSON); standard output when not set
//
// Only the requests after the warm-up are counted, in metrics of its own
// (measured_*), so the warm-up and the requests of setup() that find the
// places are in none of them.
import http from 'k6/http';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';

const base = (__ENV.BASE || '').replace(/\/+$/, '');
const rate = parseInt(__ENV.RATE || '100', 10);
const duration = parseInt(__ENV.DURATION || '30', 10);
const out = __ENV.OUT || 'stdout';
const warmup = 3;
const installs = 20000;

// Virtual users: enough ready for answers that take a fifth of a second,
// and room to grow for answers that take a full second. Past that k6 counts
// the requests it could not start, and the check reports them.
const ready = Math.min(Math.max(Math.ceil(rate / 5), 50), 600);
const most = Math.min(Math.max(rate, 100), 1200);

export const options = {
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'p(99.9)', 'max'],
  setupTimeout: '120s',
  scenarios: {
    mix: {
      executor: 'constant-arrival-rate', rate: rate, timeUnit: '1s', duration: (warmup + duration) + 's',
      preAllocatedVUs: ready, maxVUs: most, gracefulStop: '15s',
    },
  },
};

// A refusal (4xx) is an answer; only a server error or no answer is a failure.
http.setResponseCallback(http.expectedStatuses({ min: 200, max: 499 }));

const requests = new Counter('measured_requests');
const errors = new Counter('measured_errors');
const refused = new Counter('measured_refused');
const limited = new Counter('measured_limited');
const answered = new Trend('measured_duration', true);

const mix = [
  ['searchLocality', 26], ['searchSorted', 8], ['searchCity', 6], ['searchState', 2], ['searchNext', 10],
  ['details', 22], ['suggest', 14], ['count', 7], ['helpers', 3], ['config', 2],
];
const total = mix.reduce((sum, m) => sum + m[1], 0);
const sorts = ['newest', 'rentLowToHigh', 'rentHighToLow', 'nearest', 'ratingHighToLow'];

function any(list) { return list[Math.floor(Math.random() * list.length)]; }

function kind() {
  let n = Math.floor(Math.random() * total);
  for (const m of mix) {
    if (n < m[1]) return m[0];
    n -= m[1];
  }
  return mix[0][0];
}

function getJSON(path) {
  const res = http.get(base + path, { headers: { 'X-Device-Id': 'c0ffee00c0ffee00c0ffee00c0ffee06', 'X-Client-Version': 'k6' } });
  if (res.status !== 200) return null;
  try { return res.json(); } catch (e) { return null; }
}

// Limits of setup(): the same as those of the built-in generator's Discover.
const maxCityLookups = 20;
const maxFirstSearches = 20;
const maxMoreSearches = 20;
const maxLocalities = 400;

// Finds places and listings the way an app does: places through the
// suggestions, each place's city by its name, and listings, further pages
// and neighbouring localities through searches. Nothing about the bench's
// data is written into this file.
export function setup() {
  if (!base) throw new Error('BASE is not set');
  const t = { localities: [], cities: [], states: [], listings: [], cursors: [], words: [] };
  const seen = {};
  const inStates = {};
  const cityNames = [];
  const knownCity = {};
  const add = (p) => {
    if (!p || !p.id || seen[p.id]) return;
    seen[p.id] = true;
    t.words.push(String(p.name).toLowerCase());
    if (p.state) inStates[String(p.state).toLowerCase()] = true;
    const city = String(p.city || '').toLowerCase();
    if (city && !knownCity[city]) {
      knownCity[city] = true;
      cityNames.push(p.city);
    }
    if (p.kind === 'locality' || p.kind === 'area' || p.kind === 'landmark') {
      if (t.localities.length < maxLocalities) t.localities.push(p.id);
    } else if (p.kind === 'city') {
      t.cities.push(p.id);
    }
  };
  const suggest = (q) => {
    const res = getJSON('/locations/suggest?q=' + encodeURIComponent(q));
    if (!res || !res.items) return false;
    for (const p of res.items) add(p);
    return true;
  };
  for (const q of ['sa', 'ko', 'ma', 'ra', 'ba', 'na', 'ga', 'pa', 'de', 'mu', 'ch', 'be', 'hy', 'pu', 'ah', 'ja', 'lu', 'ka']) {
    if (!suggest(q)) throw new Error('the place suggestions did not answer');
  }
  for (let i = 0; i < cityNames.length && i < maxCityLookups; i++) suggest(cityNames[i]);
  if (t.localities.length === 0) throw new Error('the server suggests no localities; is the bench loaded?');
  const regions = getJSON('/locations/regions');
  if (regions && regions.states) {
    for (const s of regions.states) {
      if (inStates[String(s.name).toLowerCase()]) t.states.push(s.id);
    }
  }
  const search = (place) => {
    const page = getJSON('/listings/search?placeId=' + encodeURIComponent(place));
    if (!page || !page.items) return;
    for (const it of page.items) t.listings.push(it.id);
    if (page.nextCursor) {
      t.cursors.push('/listings/search?placeId=' + encodeURIComponent(place) + '&cursor=' + encodeURIComponent(page.nextCursor));
    }
    for (const p of page.nearbyLocalities || []) add(p);
  };
  const first = t.cities.slice(0, maxCityLookups).concat(t.localities.slice(0, maxFirstSearches));
  const searched = t.localities.length;
  for (const place of first) search(place);
  const found = t.localities.slice(searched);
  const step = Math.max(Math.floor(found.length / maxMoreSearches), 1);
  for (let i = 0; i < found.length && i / step < maxMoreSearches; i += step) search(found[i]);
  if (t.listings.length === 0) throw new Error('the searches show no listing; is the bench loaded?');
  return t;
}

function path(t, k) {
  // The rent limit as the app sends it: whole thousands of rupees, from
  // 8,000 to 48,000 (the same as internal/loadtest).
  const rent = (8 + Math.floor(Math.random() * 41)) * 100000;
  const place = encodeURIComponent(any(t.localities));
  switch (k) {
    case 'searchLocality':
      return '/listings/search?placeId=' + place + '&radiusKm=5&rentMaxPaise=' + rent;
    case 'searchSorted':
      return '/listings/search?placeId=' + place + '&sort=' + any(sorts) + '&rentMaxPaise=' + rent;
    case 'searchCity':
      if (t.cities.length > 0) return '/listings/search?placeId=' + encodeURIComponent(any(t.cities)) + '&rentMaxPaise=' + rent;
      return '/listings/search?placeId=' + place;
    case 'searchState':
      if (t.states.length > 0) return '/listings/search?placeId=' + encodeURIComponent(any(t.states)) + '&rentMaxPaise=' + rent;
      return '/listings/search?placeId=' + place;
    case 'searchNext':
      if (t.cursors.length > 0) return any(t.cursors);
      return '/listings/search?placeId=' + place;
    case 'details':
      return '/listings/' + any(t.listings);
    case 'suggest': {
      const word = any(t.words);
      return '/locations/suggest?q=' + encodeURIComponent(word.slice(0, 2 + Math.floor(Math.random() * 5)));
    }
    case 'count':
      return '/listings/search/count?placeId=' + place + '&bhk=bhk2&rentMaxPaise=' + rent;
    case 'helpers':
      if (t.cities.length > 0) return '/search/helpers?city=' + any(t.cities).replace(/^city:/, '');
      return '/search/helpers';
    default:
      return '/config';
  }
}

// One request of one visitor. Each of the 20,000 installs has its own
// network address, as visitors behind Cloudflare do. A request counts when
// it was started after the warm-up.
export default function (t) {
  const counts = Date.now() - exec.scenario.startTime >= warmup * 1000;
  const d = Math.floor(Math.random() * installs);
  const res = http.get(base + path(t, kind()), {
    responseType: 'none',
    headers: {
      'X-Device-Id': ('00000000000000000000000000000000' + (0x6b360000 + d).toString(16)).slice(-32),
      'CF-Connecting-IP': '10.' + (100 + ((d >> 16) & 255)) + '.' + ((d >> 8) & 255) + '.' + (d & 255),
      'X-Client-Version': 'k6',
    },
  });
  if (!counts) return;
  requests.add(1);
  if (res.status === 429) {
    limited.add(1);
  } else if (res.status === 0 || res.status >= 500) {
    errors.add(1);
    if (res.status === 503) refused.add(1);
  } else {
    answered.add(res.timings.duration);
  }
}

// The metrics as k6 holds them, for the check program to read
// (internal/check/k6.go). The places setup() found are left out.
export function handleSummary(data) {
  const files = {};
  files[out] = JSON.stringify({ metrics: data.metrics, state: data.state });
  return files;
}
