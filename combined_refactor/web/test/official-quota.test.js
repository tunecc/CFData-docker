const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const path = require('node:path');

global.window = {};
eval(fs.readFileSync(path.join(__dirname, '..', 'common.js'), 'utf8'));
const normalize = global.window.normalizeOfficialQuotaRows;
const validate = global.window.validateOfficialQuotaRows;
const migrate = global.window.migrateLegacyOfficialQuota;
const formatScheduleTime = global.window.formatScheduleTimeInZone;
const MAX_ROWS = global.window.OFFICIAL_QUOTA_MAX_ROWS;

test('配额行规范化：去空格、转大写、丢弃空 DC', () => {
    assert.deepEqual(normalize([
        { dc: ' hkg ', count: '3' },
        { dc: '', count: 5 },
        { dc: 'nrt', count: 2 },
    ]), [
        { dc: 'HKG', count: 3 },
        { dc: 'NRT', count: 2 },
    ]);
});

test('配额行校验：重复 DC 与数量范围', () => {
    assert.equal(validate([{ dc: 'HKG', count: 3 }]), null);
    assert.match(validate([{ dc: 'HKG', count: 3 }, { dc: 'hkg', count: 2 }]), /重复/);
    assert.match(validate([{ dc: 'HKG', count: 0 }]), /1-100000/);
    assert.match(validate([{ dc: 'HKG', count: 100001 }]), /1-100000/);
    const tooMany = Array.from({ length: MAX_ROWS + 1 }, (_, i) => ({ dc: 'DC' + i, count: 1 }));
    assert.match(validate(tooMany), /最多/);
});

test('旧配置迁移：offdc + offstop 转一行，0 回退默认 20', () => {
    assert.deepEqual(migrate(' hkg ', 5), [{ dc: 'HKG', count: 5 }]);
    assert.deepEqual(migrate('NRT', 0), [{ dc: 'NRT', count: 20 }]);
    assert.deepEqual(migrate('NRT', -1), [{ dc: 'NRT', count: 20 }]);
    assert.deepEqual(migrate('', 5), []);
});

test('调度时间按时区格式化，不依赖浏览器本地时区', () => {
    assert.equal(formatScheduleTime('2026-10-27T20:00:00Z', 'Asia/Shanghai'), '2026/10/28 04:00:00');
    assert.equal(formatScheduleTime('', 'Asia/Shanghai'), '');
    assert.equal(formatScheduleTime('not-a-date', 'Asia/Shanghai'), 'not-a-date');
});
