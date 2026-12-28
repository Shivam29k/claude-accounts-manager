// The page's helper functions (public/lib.js). Optional: needs Node.js (node --test test/*.test.mjs).
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { axisStep, chartBins, compact, modelInfo, money, plan } from '../public/lib.js';

test('page helpers: model names, plans, numbers, chart buckets', () => {
  assert.deepEqual(modelInfo('claude-opus-5-5'), { fam: 'opus', ver: '5.5' });
  assert.deepEqual(modelInfo('claude-haiku-4-5-20251001'), { fam: 'haiku', ver: '4.5' });
  assert.deepEqual(modelInfo('claude-opus-5'), { fam: 'opus', ver: '5' });
  assert.deepEqual(modelInfo('claude-opus-5-6'), { fam: 'opus', ver: '5.6' });
  assert.deepEqual(modelInfo('claude-sonnet-5-6'), { fam: 'sonnet', ver: '5.6' });
  assert.deepEqual(modelInfo('claude-mythos-5-2'), { fam: 'mythos', ver: '5.2' });
  assert.deepEqual(modelInfo('claude-3-5-sonnet-20241022'), { fam: 'sonnet', ver: '3.5' });
  assert.deepEqual(modelInfo('<synthetic>'), { fam: 'other', ver: null });
  assert.equal(plan({ plan: 'team', rateLimitTier: 'default_claude_max_5x' }), 'Team 5x');
  assert.equal(plan({ plan: 'pro', rateLimitTier: 'default_claude_pro' }), 'Pro');
  assert.equal(compact(950), '950');
  assert.equal(compact(1234), '1.2K');
  assert.equal(compact(98_200_000), '98M');
  assert.equal(money(0.4199), '$0.42');
  assert.equal(money(123.4), '$123');
  assert.equal(money(13989.07), '$14K');
  assert.equal(money(13989.07, true), '$13,989');
  assert.deepEqual(axisStep(23_000_000), { step: 10_000_000, top: 30_000_000 });
  const now = new Date(2026, 9, 18, 12, 30).getTime();
  assert.equal(chartBins('24h', null, now).out.length, 24);
  assert.equal(chartBins('7d', null, now).out.length, 7);
  assert.equal(chartBins('30d', null, now).out.length, 30);
  assert.equal(chartBins('all', new Date(2026, 6, 1).getTime(), now).out.length, 16); // > 60 days -> weekly
});
