// A person buys two seats on the web page in a real browser. This also proves that the content security
// policy does not block the page itself.
import { browser } from 'k6/browser';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const bought = new Counter('tickets_bought');

export const options = {
  scenarios: { page: { executor: 'shared-iterations', options: { browser: { type: 'chromium' } } } },
  thresholds: { checks: ['rate==1'], tickets_bought: ['count==1'] },
};

export default async function () {
  const page = await browser.newPage();
  const problems = [];
  page.on('console', message => { if (message.type() === 'error') problems.push(message.text()); });
  try {
    await page.goto(`${__ENV.BASE}/#${__ENV.TOKEN}`);
    const status = text => page.waitForFunction(`document.getElementById('status').textContent.includes('${text}')`, { timeout: 40000 });
    await status('Choose an event');
    await page.locator('article button').click();
    await status('waiting room');
    await status('It is your turn');
    await page.locator('#hold').click();
    await status('are yours until');
    await page.locator('#cancel').click();
    await status('Cancelled');
    await page.locator('#hold').click();
    await status('are yours until');
    await page.locator('#pay').click();
    await status('Paid. Your seats');
    bought.add(1);
    check(problems, { 'no errors in the console': list => list.length === 0 });
    check(page.url(), { 'the token is not in the address bar': url => !url.includes('#') });
  } finally {
    console.log(await page.locator('#status').textContent(), problems.join('; '));
    await page.close();
  }
}
