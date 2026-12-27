// S6: time a whole reconciliation run (RCN-NFR-01: 100,000 transfers in under 60 seconds).
// Not a constant-rate test: it starts one run, polls until it finishes, and repeats RUNS times in sequence.
//
//   bash perf/run.sh k6/run-duration.js -e NAME=baseline -e BASE_URL=http://reconciliation:8086/api/v1 \
//        -e BODY=data/run-body.json -e LIMIT_S=60 -e RUNS=3
//
// Change STATUS_FIELD and DONE if your run resource uses other names.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Trend } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://localhost:8086/api/v1';
const START_PATH = __ENV.START_PATH || '/reconciliation-runs';
const STATUS_FIELD = __ENV.STATUS_FIELD || 'status';
const DONE = (__ENV.DONE || 'COMPLETED,PARTIAL,FAILED').split(',');
const LIMIT_S = Number(__ENV.LIMIT_S || 60);
const RUNS = Number(__ENV.RUNS || 3);
const NAME = __ENV.NAME || 'run';
const body = open(`../${__ENV.BODY || 'data/run-body.json'}`);

const auth = { Authorization: `Bearer ${__ENV.OPERATOR_TOKEN}` };

const runDuration = new Trend('run_duration', true);

export const options = {
  scenarios: { runs: { executor: 'per-vu-iterations', vus: 1, iterations: RUNS, maxDuration: '30m' } },
  thresholds: { run_duration: [`max<${LIMIT_S * 1000}`] },
};

export default function () {
  const t0 = Date.now();
  const res = http.post(BASE_URL + START_PATH, body.replaceAll('{uuid}', `${Date.now()}-${__ITER}`), {
    headers: { ...auth, 'Content-Type': 'application/json', 'Idempotency-Key': `k6-run-${Date.now()}-${__ITER}` },
  });
  check(res, { 'run accepted': (r) => [200, 201, 202].includes(r.status) });
  const id = res.json('id') || res.json('run_id');
  let status = res.json(STATUS_FIELD);
  while (!DONE.includes(status)) {
    if (Date.now() - t0 > 30 * 60 * 1000) break;
    sleep(0.5);
    status = http.get(`${BASE_URL}${START_PATH}/${id}`, { headers: auth, tags: { name: `GET ${START_PATH}/{id}` } }).json(STATUS_FIELD);
  }
  runDuration.add(Date.now() - t0);
  console.log(`run ${__ITER + 1}: ${status} in ${((Date.now() - t0) / 1000).toFixed(1)} s`);
  sleep(5);
}

export function handleSummary(data) {
  const v = data.metrics.run_duration ? data.metrics.run_duration.values : {};
  const row = { name: NAME, runs: RUNS, min_s: +(v.min / 1000).toFixed(1), med_s: +(v.med / 1000).toFixed(1),
                max_s: +(v.max / 1000).toFixed(1), limit_s: LIMIT_S, met: v.max < LIMIT_S * 1000 };
  const text = `\n  ${NAME}: ${RUNS} runs   min ${row.min_s} s   median ${row.med_s} s   max ${row.max_s} s` +
               `   NFR < ${LIMIT_S} s: ${row.met ? 'MET' : 'NOT MET'}\n  RESULT ${JSON.stringify(row)}\n`;
  return { stdout: text, [`results/${NAME}-${Date.now()}.json`]: JSON.stringify(row, null, 2) };
}
