// A k6 load test: a swarm of agents and one person share the gateway.
//
// Run it with "make load", which starts a gateway and two fake model
// servers, runs this script against them, and then checks from outside
// that nothing was left held (scripts/local.sh).
//
// The swarm is 20 agents. Each holds a conversation of several turns, and
// every turn sends the whole conversation so far, as a coding agent does.
// That is more work than the servers can run at once, so requests wait in
// line for the whole run. The person asks one short question every two
// seconds.
//
// k6 reads a streamed reply to its end before the script sees it, so this
// checks that every reply arrives whole. Time to the first token is on the
// gateway's /metrics page instead.
import http from 'k6/http';
import { check, sleep } from 'k6';

// One address, or several separated by commas. With several, requests
// alternate between them, which is how the load is sent to two gateways at
// once to measure that against using one at a time.
const urls = (__ENV.GATEWAY_URL || 'http://localhost:8080').split(',');
let sent = 0;
const duration = __ENV.DURATION || '20s';
// How long one request may take. When the run's time is up, k6 gives the
// requests still running 30 seconds and then drops them without counting
// them as failed. So a check that must notice a request that hangs sets
// this below 30 seconds, and the hung request fails by itself.
const requestTimeout = __ENV.REQUEST_TIMEOUT || '120s';

export const options = {
  scenarios: {
    swarm: { executor: 'constant-vus', exec: 'agent', vus: Number(__ENV.AGENTS || 20), duration: duration },
    person: { executor: 'constant-arrival-rate', exec: 'person', rate: 1, timeUnit: '2s', duration: duration, preAllocatedVUs: 5 },
  },
  thresholds: {
    http_req_failed: ['rate==0'], // no request is refused or fails
    checks: ['rate==1'], // every reply arrives whole
    // These two set no limit. Naming them makes k6 print how long each
    // kind of request took, which is the number a fairness rule changes.
    'http_req_duration{scenario:swarm}': ['max>=0'],
    'http_req_duration{scenario:person}': ['max>=0'],
  },
};

// ask sends one streamed chat request and checks the reply is whole:
// every token up to the cap, then [DONE], and no error event.
function ask(key, messages, replyTokens) {
  const res = http.post(
    `${urls[(__VU + sent++) % urls.length]}/v1/chat/completions`,
    JSON.stringify({
      model: 'fake-model',
      stream: true,
      stream_options: { include_usage: true },
      max_tokens: replyTokens,
      messages: messages,
    }),
    { headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' }, timeout: requestTimeout },
  );
  const body = res.body || '';
  check(res, {
    'status is 200': (r) => r.status === 200,
    'reply has its last token': () => body.includes(`"content":"tok${replyTokens - 1} "`),
    'reply ends with [DONE]': () => body.trimEnd().endsWith('data: [DONE]'),
    'reply has no error event': () => !body.includes('"error"'),
  });
}

// One agent: a conversation that grows by a tool result and a reply each
// turn. The first message is different for every conversation, so no two
// share cached text by accident.
export function agent() {
  const messages = [{ role: 'user', content: `Agent ${__VU}, task ${__ITER}. ` + 'Here is the repository. '.repeat(200) }];
  for (let turn = 0; turn < 6; turn++) {
    ask(__ENV.SWARM_KEY || 'dev-swarm-key', messages, 30);
    // A real agent runs a tool between turns. With THINK set, the agents
    // are not all asking at once, so the servers have free slots and
    // what fills up is the memory that holds their conversations.
    if (__ENV.THINK) sleep(Number(__ENV.THINK));
    messages.push({ role: 'assistant', content: 'I will run the tests. '.repeat(5) });
    messages.push({ role: 'user', content: `Tool result ${turn}. ` + 'ok '.repeat(60) });
  }
}

// The person: a short question with a short answer.
export function person() {
  ask(__ENV.LAPTOP_KEY || 'dev-laptop-key', [{ role: 'user', content: `Quick question ${__ITER}?` }], 5);
}
