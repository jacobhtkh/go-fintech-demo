// End-to-end demo of the ledger API, typed by the go2ts-generated contract.
//
//   make demo                                  # starts everything, then runs this
//   npx tsx --env-file=../.env demo.ts         # against an API you started yourself
import { createHmac, randomUUID, timingSafeEqual } from 'node:crypto';
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { setTimeout as sleep } from 'node:timers/promises';
import type {
  Account,
  CreateAccountRequest,
  CreateWebhookEndpointRequest,
  CreateWebhookEndpointResponse,
  ErrorResponse,
  Transfer,
  TransferRequest,
  TransferSettledEvent,
} from './api.generated.ts';

const apiURL = process.env.API_URL ?? 'http://127.0.0.1:8088';
const apiKey = process.env.LEDGER_API_KEY;
if (!apiKey) {
  console.error(
    'LEDGER_API_KEY is not set (make demo sets it; or pass --env-file=../.env)',
  );
  process.exit(1);
}

type ApiResponse = { status: number; headers: Headers; body: unknown };

// call sends one JSON request. auth: false leaves out the API key, to show
// that the API rejects it.
async function call(
  method: string,
  path: string,
  options: {
    body?: unknown;
    headers?: Record<string, string>;
    auth?: boolean;
  } = {},
): Promise<ApiResponse> {
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    ...options.headers,
  };
  if (options.auth !== false) headers.Authorization = `Bearer ${apiKey}`;
  const response = await fetch(apiURL + path, {
    method,
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
  });
  const text = await response.text();
  return {
    status: response.status,
    headers: response.headers,
    body: text ? JSON.parse(text) : null,
  };
}

// expectStatus stops the demo unless the response has the wanted status, and
// returns its body typed as T. The demo fails loudly instead of carrying on.
function expectStatus<T>(response: ApiResponse, want: number, what: string): T {
  if (response.status !== want) {
    throw new Error(
      `${what}: got ${response.status}, want ${want}: ${JSON.stringify(response.body)}`,
    );
  }
  return response.body as T;
}

// pounds formats minor units for display only; amounts stay integers.
const pounds = (pence: number) => `£${(pence / 100).toFixed(2)}`;

// Step 1: no API key, no access.
const unauthorized = expectStatus<ErrorResponse>(
  await call('GET', '/accounts/00000000-0000-0000-0000-000000000000', {
    auth: false,
  }),
  401,
  'request without API key',
);
console.log(`Auth Check: request without API key -> 401 ${unauthorized.code}`);

// Step 2: open two accounts. Alice's balance is funded by a real transfer
// from the GBP funding account, so the books balance from the start.
async function openAccount(request: CreateAccountRequest): Promise<Account> {
  return expectStatus<Account>(
    await call('POST', '/accounts', { body: request }),
    201,
    `open ${request.owner_name}`,
  );
}
const alice = await openAccount({
  owner_name: 'Alice',
  currency: 'GBP',
  initial_balance: 10_000,
});
const bob = await openAccount({ owner_name: 'Bob', currency: 'GBP' });
console.log(
  `Seeded ${alice.owner_name} (${pounds(alice.balance)} GBP) & ${bob.owner_name} (${pounds(bob.balance)} GBP)`,
);

// verify is the merchant's signature check, exactly as in the README: reject
// stale timestamps, then compare the HMAC of "timestamp.body" in constant time.
function verify(
  secret: string,
  timestamp: string,
  signature: string,
  rawBody: string,
): boolean {
  if (Math.abs(Date.now() / 1000 - Number(timestamp)) > 300) return false;
  const expected =
    'sha256=' +
    createHmac('sha256', secret).update(`${timestamp}.${rawBody}`).digest('hex');
  return (
    expected.length === signature.length &&
    timingSafeEqual(Buffer.from(expected), Buffer.from(signature))
  );
}

// The fake merchant: verifies every delivery, then replies 503, 503, 200 to
// each event, so every event shows the engine retrying with backoff.
const scriptedReplies = [503, 503, 200];
const repliesByTransfer = new Map<string, number[]>(); // transfer_id -> statuses sent
let webhookSecret = ''; // known once registered
let badSignatures = 0;
const receiver = createServer((request, response) => {
  const chunks: Buffer[] = [];
  request.on('data', (chunk: Buffer) => chunks.push(chunk));
  request.on('end', () => {
    const rawBody = Buffer.concat(chunks).toString('utf8'); // verify the raw bytes, before parsing
    const valid = verify(
      webhookSecret,
      String(request.headers['x-webhook-timestamp']),
      String(request.headers['x-webhook-signature']),
      rawBody,
    );
    if (!valid) {
      badSignatures++;
      response.writeHead(401).end();
      return;
    }
    const event = JSON.parse(rawBody) as TransferSettledEvent;
    const replies = repliesByTransfer.get(event.data.transfer_id) ?? [];
    const status = scriptedReplies[Math.min(replies.length, scriptedReplies.length - 1)];
    replies.push(status);
    repliesByTransfer.set(event.data.transfer_id, replies);
    response.writeHead(status).end();
  });
});
// Port 0 lets the OS pick a free port, so every run gets a fresh URL.
await new Promise<void>((resolve) => receiver.listen(0, '127.0.0.1', resolve));
const receiverURL = `http://127.0.0.1:${(receiver.address() as AddressInfo).port}/webhooks`;

const registration: CreateWebhookEndpointRequest = {
  url: receiverURL,
  event_types: ['transfer.settled'],
};
const registered = expectStatus<CreateWebhookEndpointResponse>(
  await call('POST', '/webhooks', { body: registration }),
  201,
  'register webhook',
);
webhookSecret = registered.secret; // shown once: the merchant stores it now
console.log(`Webhook Registered: ${receiverURL} (signing secret received once)`);

// transfer sends POST /transfers with an Idempotency-Key. A 409 means a
// request with this key is still running, so it waits for Retry-After and
// asks again with the same key, as a well-behaved client should.
async function transfer(
  key: string,
  request: TransferRequest,
): Promise<ApiResponse> {
  for (let attempt = 1; ; attempt++) {
    const response = await call('POST', '/transfers', {
      body: request,
      headers: { 'Idempotency-Key': key },
    });
    if (response.status !== 409 || attempt === 5) return response;
    const retryAfter = Number(response.headers.get('Retry-After') ?? '1');
    await sleep(retryAfter * 1000);
  }
}

// Step 3: a client fires the same payment 5 times at once (a double-click, a
// retry storm). The key makes it happen once; every response is the same
// transfer, and the duplicates are marked Idempotent-Replayed.
const paymentKey = randomUUID();
const payment: TransferRequest = {
  from_account_id: alice.id,
  to_account_id: bob.id,
  amount: 2_500, // £25.00
  currency: 'GBP',
};
const duplicates = await Promise.all(
  Array.from({ length: 5 }, () => transfer(paymentKey, payment)),
);
const transfers = duplicates.map((response) =>
  expectStatus<Transfer>(response, 201, 'duplicate payment'),
);
const transferIDs = new Set(transfers.map((t) => t.transfer_id));
const replayed = duplicates.filter(
  (response) => response.headers.get('Idempotent-Replayed') === 'true',
).length;
if (transferIDs.size !== 1 || replayed !== 4) {
  throw new Error(
    `idempotency broken: ${transferIDs.size} transfer IDs, ${replayed} replays`,
  );
}
console.log(
  `Idempotency Test: Fired 5 duplicate requests with key=${paymentKey.slice(0, 8)}... -> 1 executed, 4 replayed (same transfer_id)`,
);

// Step 4: reusing the key for a different payment is a client bug, and is
// rejected rather than silently replaying the old response.
const reused = expectStatus<ErrorResponse>(
  await transfer(paymentKey, { ...payment, amount: 9_999 }),
  422,
  'reused key',
);
console.log(
  `Key Reuse Check: same key, different amount -> 422 ${reused.code}`,
);

// Step 5: 20 different £10 payments race to spend Alice's remaining £75.
// Row locking lets exactly 7 through; the rest are rejected, never overdrawn.
const parallelAmount = 1_000; // £10.00 each
const parallel = await Promise.all(
  Array.from({ length: 20 }, () =>
    transfer(randomUUID(), { ...payment, amount: parallelAmount }),
  ),
);
const settled = parallel.filter((response) => response.status === 201).length;
const rejected = parallel.filter(
  (response) =>
    response.status === 422 &&
    (response.body as ErrorResponse).code === 'insufficient_funds',
).length;

const settledNum = 7;
const rejectedNum = 13;

if (settled !== settledNum || rejected !== rejectedNum) {
  throw new Error(
    `concurrency broken: ${settled} settled, ${rejected} rejected; want ${settledNum} and ${rejectedNum}`,
  );
}
console.log(
  `Concurrency Stress Test: Fired ${settledNum + rejectedNum} parallel ${pounds(parallelAmount)} transfers -> ${settled} settled, ${rejected} rejected (422 insufficient_funds)`,
);

// getAccount reads an account's current balance back from the API.
async function getAccount(id: string): Promise<Account> {
  return expectStatus<Account>(
    await call('GET', `/accounts/${id}`),
    200,
    `get account ${id}`,
  );
}
const [aliceNow, bobNow] = await Promise.all([
  getAccount(alice.id),
  getAccount(bob.id),
]);
// Alice paid the duplicate-protected payment once, plus each parallel
// payment that settled; Bob received exactly the same.
const moved = payment.amount + settled * parallelAmount;
const expectedAlice = alice.balance - moved;
const expectedBob = bob.balance + moved;
if (aliceNow.balance !== expectedAlice || bobNow.balance !== expectedBob) {
  throw new Error(
    `balances wrong: Alice ${pounds(aliceNow.balance)}, Bob ${pounds(bobNow.balance)}; want ${pounds(expectedAlice)} and ${pounds(expectedBob)}`,
  );
}
// Transfers only move money between them, so their total must not change.
const totalBefore = alice.balance + bob.balance;
const totalNow = aliceNow.balance + bobNow.balance;
if (totalNow !== totalBefore) {
  throw new Error(
    `money created or lost: total ${pounds(totalNow)}, was ${pounds(totalBefore)}`,
  );
}
console.log(
  `Balance Check: Alice ${pounds(aliceNow.balance)} + Bob ${pounds(bobNow.balance)} = ${pounds(totalNow)}, same as the starting ${pounds(totalBefore)}`,
);

// Step 6: every settled transfer (1 from Step 3, 7 from Step 5) produced a
// transfer.settled event in the outbox. Wait until the merchant has accepted
// each one, after its two scripted 503s.
const settledIDs = [
  transfers[0].transfer_id,
  ...parallel
    .filter((response) => response.status === 201)
    .map((response) => (response.body as Transfer).transfer_id),
];
const allDelivered = () =>
  settledIDs.every((id) => repliesByTransfer.get(id)?.at(-1) === 200);
const deadline = Date.now() + 20_000;
while (!allDelivered() && Date.now() < deadline) await sleep(100);
receiver.closeAllConnections();
receiver.close();
if (!allDelivered() || badSignatures > 0) {
  throw new Error(
    `webhooks: ${settledIDs.filter((id) => repliesByTransfer.get(id)?.at(-1) === 200).length}/${settledIDs.length} delivered, ${badSignatures} bad signatures`,
  );
}
const story = repliesByTransfer
  .get(settledIDs[0])!
  .map(
    (status, i) =>
      `Attempt ${i + 1} (${status === 200 ? '200 OK, HMAC verified' : status})`,
  )
  .join(' -> ');
console.log(`Webhook Delivery: ${story}`);
console.log(
  `Webhook Summary: ${settledIDs.length}/${settledIDs.length} transfer.settled events delivered, every attempt HMAC verified`,
);
