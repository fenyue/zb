# -*- coding: utf-8 -*-
"""lessons 分片计数制工具（参考实现，零依赖）。

用法（建议设置 PYTHONUTF8=1 保证 UTF-8 输出）：
  python lessons.py top <片段> [<片段> ...]   # 各片段按计数降序输出前 10 条全文 + 近 7 天新增保底
  python lessons.py bump <片段> <编号>        # 条目命中/应验，计数 +1
  python lessons.py add <片段> <日期> <摘要> <根因> <正确模式>  # 追加新条目（编号自动全局递增，计数=1）
  python lessons.py stats                     # 各片段条目数与计数 top3

片段名与分片文件主名一致（见同目录 README.md 的片段表）。
计数文件 counts.json；编号全局唯一，旧条目保留历史号，新条目从当前最大号+1 递增。
"""
import datetime, json, os, re, sys

HERE = os.path.dirname(os.path.abspath(__file__))
COUNTS = os.path.join(HERE, 'counts.json')
TODAY = datetime.date.today()

def parse_item_date(line):
    """取条目日期字段。无年份按当年解析、落在未来则回退一年（跨年视角）；
    复合日期（如 08-24/26）解析失败返回 None，不参与新条目筛选（fail-closed）。"""
    parts = line.split(' | ')
    if len(parts) < 2:
        return None
    d = parts[1].strip()
    m = re.match(r'^(\d{4})-(\d{1,2})-(\d{1,2})$', d)
    if m:
        y, mo, dy = int(m.group(1)), int(m.group(2)), int(m.group(3))
    else:
        m = re.match(r'^(\d{1,2})-(\d{1,2})$', d)
        if not m:
            return None
        y, mo, dy = TODAY.year, int(m.group(1)), int(m.group(2))
    try:
        ret = datetime.date(y, mo, dy)
        if ret > TODAY:
            ret = ret.replace(year=y - 1)
        return ret
    except ValueError:
        return None

def load_counts():
    with open(COUNTS, encoding='utf-8') as f:
        return json.load(f)

def save_counts(c):
    with open(COUNTS, 'w', encoding='utf-8') as f:
        json.dump(c, f, ensure_ascii=False, indent=1)

def slice_path(sl):
    return os.path.join(HERE, sl + '.md')

def read_items(sl):
    """返回 [(编号, 行原文)]，跳过头注。"""
    items = []
    for line in open(slice_path(sl), encoding='utf-8'):
        s = line.rstrip('\n')
        m = re.match(r'^(\d+(?:/\d+)?) \| ', s)
        if m:
            items.append((m.group(1), s))
    return items

def next_id_all(counts):
    mx = 0
    for sl, m in counts.items():
        for k in m:
            mx = max(mx, int(re.match(r'\d+', k).group()))
    return mx + 1

def die(msg):
    print('ERROR:', msg); sys.exit(1)

def main():
    if len(sys.argv) < 2:
        die(__doc__)
    cmd = sys.argv[1]
    counts = load_counts()

    if cmd == 'top':
        if len(sys.argv) < 3:
            die('用法: top <片段> [<片段> ...]')
        for sl in sys.argv[2:]:
            if sl not in counts:
                die('未知片段 %s（现有: %s）' % (sl, ', '.join(counts)))
            items = read_items(sl)
            c = counts[sl]
            ranked = sorted(items, key=lambda x: (-c.get(x[0], 0), int(re.match(r'\d+', x[0]).group())))
            top = ranked[:10]
            print('## lessons·%s（top %d / 共 %d 条）' % (sl, min(10, len(ranked)), len(ranked)))
            for num, line in top:
                print(line)
            cutoff = TODAY - datetime.timedelta(days=7)
            recent = []
            for n, l in ranked[len(top):]:
                d = parse_item_date(l)
                if d is not None and d >= cutoff:
                    recent.append((n, l))
            if recent:
                print('## lessons·%s 新增近7天·保底注入 %d 条（计数未进top10）' % (sl, len(recent)))
                for num, line in recent:
                    print(line)
            print()

    elif cmd == 'bump':
        if len(sys.argv) != 4:
            die('用法: bump <片段> <编号>')
        sl, num = sys.argv[2], sys.argv[3]
        if sl not in counts or num not in counts[sl]:
            die('片段/编号不存在: %s #%s' % (sl, num))
        counts[sl][num] += 1
        save_counts(counts)
        print('OK %s #%s -> %d' % (sl, num, counts[sl][num]))

    elif cmd == 'add':
        if len(sys.argv) < 7:
            die('用法: add <片段> <日期> <摘要> <根因> <正确模式>')
        sl = sys.argv[2]
        if sl not in counts:
            die('未知片段 %s（现有: %s）' % (sl, ', '.join(counts)))
        date, brief, root, fix = sys.argv[3:7]
        nid = next_id_all(counts)
        line = '%d | %s | %s | %s | %s' % (nid, date, brief, root, fix)
        with open(slice_path(sl), 'a', encoding='utf-8') as f:
            f.write(line + '\n')
        counts[sl][str(nid)] = 1
        save_counts(counts)
        print('OK 新增 %s #%d' % (sl, nid))

    elif cmd == 'stats':
        for sl in sorted(counts):
            items = dict(read_items(sl))
            c = counts[sl]
            top3 = sorted(c.items(), key=lambda x: -x[1])[:3]
            top3_s = ', '.join('#%s×%d' % (k, v) for k, v in top3)
            print('%-10s %2d 条  top3: %s' % (sl, len(items), top3_s or '-'))

    else:
        die('未知子命令: ' + cmd)

if __name__ == '__main__':
    main()
