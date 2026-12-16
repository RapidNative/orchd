#!/usr/bin/env python3
"""Merge a database backup into the live database of a project.

For the case the website reports as "Database restore skipped": a project's stack was re-created,
people signed up on the fresh database before the backup could be restored, and the app now has two
sets of data. A restore would wipe the new one. This adds what the backup has and the live database
does not: accounts, rows and stored files. The live database wins every conflict; nothing in it is
changed or deleted.

Run on the orchd box, as root:

  merge-backup.py <backup id> <live database workload id>            # dry run: counts only, rolled back
  merge-backup.py <backup id> <live database workload id> --apply    # backs the live database up first

Options:
  --only-accounts   only rows that mention one of the backup's accounts (leaves seed rows out)
  --skip-tables a,b leave these public tables out
  --no-backup       with --apply: do not take a backup first
  --file <path>     read this archive instead of fetching the backup from storage

--apply takes the backup through orchd's API: set ORCHD_API_KEY (and ORCHD_URL, default
http://127.0.0.1:8080).

How rows are matched: by the table's own primary key and unique constraints. An account whose email
already exists in the live database keeps the live account, and the backup's rows are moved to it.
Everything runs in one transaction, which is rolled back if any foreign key would end up dangling.
"""
import argparse, collections, json, os, re, shutil, subprocess, sys, tarfile, tempfile, urllib.request

ENV_FILE = '/opt/orchd/secrets/backup.env'
DATA_ROOT = '/opt/orchd/data/projects'
AUTH_TABLES = ['auth.users', 'auth.identities']  # not sessions or tokens: people sign in again
STORAGE_TABLES = ['storage.buckets', 'storage.objects']
DEMO_EMAIL = 'demo@rapidnative.com'


def die(msg):
    sys.exit('merge-backup: ' + msg)


def ident(name):
    return '"' + name.replace('"', '""') + '"'


def qualified(table):
    schema, name = table.split('.', 1)
    return ident(schema) + '.' + ident(name)


def literal(value):
    return "'" + value.replace("'", "''") + "'"


def fetch(backup_id, dest):
    env = {}
    with open(ENV_FILE) as f:
        for line in f:
            key, sep, value = line.strip().partition('=')
            if sep and not key.startswith('#'):
                env[key.replace('export ', '').strip()] = value.strip().strip('"').strip("'")
    workload, stamp = backup_id.split('__', 1)
    url = '/'.join([env['ORCHD_BACKUP_S3_ENDPOINT'].rstrip('/'), env['ORCHD_BACKUP_S3_BUCKET'],
                    env.get('ORCHD_BACKUP_S3_PREFIX', 'backups').strip('/'), workload, stamp + '.tar.gz'])
    # The credentials go in on stdin, so they are not in the process list.
    config = 'user = "%s:%s"\n' % (env['ORCHD_BACKUP_S3_ACCESS_KEY_ID'], env['ORCHD_BACKUP_S3_SECRET_ACCESS_KEY'])
    r = subprocess.run(['curl', '-sS', '-f', '--max-time', '1800', '-K', '-', '--aws-sigv4',
                        'aws:amz:%s:s3' % env.get('ORCHD_BACKUP_S3_REGION', 'auto'), '-o', dest, url],
                       input=config, text=True, stderr=subprocess.PIPE)
    if r.returncode:
        die('could not fetch %s: %s' % (backup_id, r.stderr.strip()))


def read_dump(archive):
    """The COPY blocks to merge: {table: (columns, [rows as lists of COPY text fields])}."""
    tables = collections.OrderedDict()
    with tarfile.open(archive) as tar:
        member = next((m for m in tar if os.path.normpath(m.name) == 'dump.sql'), None)
        if member is None:
            die('the archive has no dump.sql (only dump backups can be merged)')
        current = None
        for raw in tar.extractfile(member):
            line = raw.decode('utf-8').rstrip('\n')
            if current is not None:
                if line == '\\.':
                    current = None
                else:
                    current.append(line.split('\t'))
                continue
            m = re.match(r'COPY (\S+) \((.*)\) FROM stdin;$', line)
            if not m:
                continue
            name = m.group(1).replace('"', '')
            rows = []
            current = rows  # always consume the block, wanted or not
            if name in AUTH_TABLES or name in STORAGE_TABLES or name.startswith('public.'):
                tables[name] = ([c.strip().strip('"') for c in m.group(2).split(',')], rows)
    return tables


class Live:
    def __init__(self, workload):
        self.container = 'tb-' + workload
        script = ('set -e; P=$(ls -d /home/node/.cache/tinbase/postgresql-*/bin/psql | tail -1); '
                  'S=$(sed -n 5p /data/db/postmaster.pid); N=$(sed -n 4p /data/db/postmaster.pid); echo "$P|$S|$N"')
        r = subprocess.run(['docker', 'exec', '-u', 'node', self.container, 'sh', '-c', script],
                           capture_output=True, text=True)
        if r.returncode:
            die('the live database is not running (open the app once to wake it): ' + r.stderr.strip())
        self.psql, self.socket, self.port = r.stdout.strip().split('|')

    def run(self, sql):
        r = subprocess.run(['docker', 'exec', '-i', '-u', 'node', self.container, self.psql, '-X', '-q', '-A', '-t',
                            '-v', 'ON_ERROR_STOP=1', '-h', self.socket, '-p', self.port, '-U', 'postgres',
                            '-d', 'postgres'], input=sql, capture_output=True, text=True)
        if r.returncode:
            die('the live database refused, nothing was changed:\n' + r.stderr.strip()[:2000])
        return r.stdout

    def json(self, sql):
        return json.loads(self.run('select coalesce(json_agg(x), \'[]\'::json) from (%s) x;' % sql))


def back_up(workload):
    key = os.environ.get('ORCHD_API_KEY')
    if not key:
        die('set ORCHD_API_KEY so the live database can be backed up first (or pass --no-backup)')
    url = os.environ.get('ORCHD_URL', 'http://127.0.0.1:8080').rstrip('/') + '/v1/workloads/%s/backups' % workload
    req = urllib.request.Request(url, data=b'{}', method='POST',
                                 headers={'Authorization': 'Bearer ' + key, 'Content-Type': 'application/json'})
    try:
        with urllib.request.urlopen(req, timeout=7200) as res:
            print('backed up the live database first: ' + json.load(res)['id'])
    except Exception as err:
        die('the backup of the live database failed, nothing was changed: %s' % err)


def orphan_counts(fks):
    """One query per foreign key: rows whose reference points at nothing."""
    parts = []
    for i, fk in enumerate(fks):
        on = ' and '.join('p.%s = c.%s' % (ident(b), ident(a)) for a, b in zip(fk['cols'], fk['refcols']))
        set_ = ' and '.join('c.%s is not null' % ident(a) for a in fk['cols'])
        parts.append('select %d as fk, count(*) as n from %s.%s c where %s and not exists (select 1 from %s.%s p where %s)'
                     % (i, ident(fk['schema']), ident(fk['tbl']), set_, ident(fk['refschema']), ident(fk['reftbl']), on))
    return ' union all '.join(parts)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('backup')
    ap.add_argument('workload')
    ap.add_argument('--apply', action='store_true')
    ap.add_argument('--only-accounts', action='store_true')
    ap.add_argument('--skip-tables', default='')
    ap.add_argument('--no-backup', action='store_true')
    ap.add_argument('--file')
    a = ap.parse_args()
    if not re.fullmatch(r'[a-z0-9]+', a.workload) or not re.fullmatch(r'[a-z0-9]+__\w+\.dump', a.backup):
        die('usage: merge-backup.py <workload>__<timestamp>.dump <live workload id>')
    if a.backup.split('__')[0] == a.workload:
        die('that backup is of this same database; merge a backup of the database it replaced')

    live = Live(a.workload)
    tmp = tempfile.mkdtemp(prefix='merge-backup.')
    try:
        archive = a.file or os.path.join(tmp, 'backup.tar.gz')
        if not a.file:
            fetch(a.backup, archive)
        merge(a, live, archive)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def merge(a, live, archive):
    tables = read_dump(archive)
    skip = {t if '.' in t else 'public.' + t for t in a.skip_tables.split(',') if t}

    # Accounts: same email, other id -> the live account takes over the backup's rows.
    ucols, urows = tables.get('auth.users', ([], []))
    if not ucols:
        die('the backup has no auth.users')
    iid, iemail = ucols.index('id'), ucols.index('email')
    live_by_email = {u['email']: u['id'] for u in
                     live.json('select id::text, lower(email) as email from auth.users where email is not null')}
    live_ids = set(live_by_email.values())
    remap, accounts = {}, set()
    for r in urows:
        email = r[iemail].lower()
        if email != DEMO_EMAIL:
            accounts.add(r[iid])
        if email in live_by_email and live_by_email[email] != r[iid]:
            remap[r[iid]] = live_by_email[email]
    new_accounts = sum(1 for r in urows if r[iid] not in live_ids and r[iid] not in remap)

    columns, sequences = collections.defaultdict(dict), {}
    for c in live.json("""select n.nspname||'.'||c.relname as t, a.attname as col, a.attidentity as identity,
          pg_get_serial_sequence(format('%I.%I', n.nspname, c.relname), a.attname) as seq
        from pg_attribute a join pg_class c on c.oid=a.attrelid join pg_namespace n on n.oid=c.relnamespace
        where a.attnum>0 and not a.attisdropped and a.attgenerated='' and c.relkind in ('r','p')
          and (n.nspname='public' or n.nspname||'.'||c.relname in ('auth.users','auth.identities','storage.buckets','storage.objects'))"""):
        columns[c['t']][c['col']] = c['identity']
        if c['seq']:
            sequences[c['t'], c['col']] = c['seq']
    primary = {r['t']: r['cols'] for r in live.json("""select n.nspname||'.'||c.relname as t,
          (select json_agg(a.attname order by k.ord) from unnest(i.indkey) with ordinality k(num,ord)
             join pg_attribute a on a.attrelid=c.oid and a.attnum=k.num) as cols
        from pg_index i join pg_class c on c.oid=i.indrelid join pg_namespace n on n.oid=c.relnamespace
        where i.indisprimary and n.nspname in ('public','auth','storage')""")}
    unique = {r['t'] for r in live.json("""select distinct n.nspname||'.'||c.relname as t from pg_index i
        join pg_class c on c.oid=i.indrelid join pg_namespace n on n.oid=c.relnamespace where i.indisunique""")}
    fks = live.json("""select n.nspname as schema, c.relname as tbl, fn.nspname as refschema, f.relname as reftbl,
          (select json_agg(a.attname order by k.ord) from unnest(x.conkey) with ordinality k(num,ord)
             join pg_attribute a on a.attrelid=c.oid and a.attnum=k.num) as cols,
          (select json_agg(a.attname order by k.ord) from unnest(x.confkey) with ordinality k(num,ord)
             join pg_attribute a on a.attrelid=f.oid and a.attnum=k.num) as refcols
        from pg_constraint x join pg_class c on c.oid=x.conrelid join pg_namespace n on n.oid=c.relnamespace
        join pg_class f on f.oid=x.confrelid join pg_namespace fn on fn.oid=f.relnamespace
        where x.contype='f' and n.nspname='public'""")

    remap_re = re.compile('|'.join(map(re.escape, remap))) if remap else None
    accounts_re = re.compile('|'.join(map(re.escape, accounts))) if accounts else None
    order = AUTH_TABLES + [t for t in tables if t.startswith('public.')] + STORAGE_TABLES
    sql = ['begin;', 'set local session_replication_role = replica;',  # no triggers: the rows already went through them
           'create temp table _merge_report (ord int, t text, backup_rows bigint, added bigint, differ bigint) on commit drop;']
    if fks:
        sql.append('create temp table _merge_fk on commit drop as %s;' % orphan_counts(fks))
    notes = []
    for n, table in enumerate(order):
        if table not in tables or table in skip:
            continue
        cols, rows = tables[table]
        if table not in columns:
            if rows:
                notes.append('%s: not in the live database, %d rows left out' % (table, len(rows)))
            continue
        if table == 'auth.users':
            rows = [r for r in rows if r[iid] not in remap]
        elif table == 'auth.identities':
            iuser = cols.index('user_id')
            rows = [r for r in rows if r[iuser] not in remap]
        elif a.only_accounts and table != 'storage.buckets':
            rows = [r for r in rows if accounts_re and accounts_re.search('\t'.join(r))]
        if not rows:
            continue
        keep = [i for i, c in enumerate(cols) if c in columns[table]]
        gone = [c for c in cols if c not in columns[table]]
        if gone and table.startswith('public.'):
            notes.append('%s: columns the live table no longer has are left out: %s' % (table, ', '.join(gone)))
        names = [cols[i] for i in keep]
        collist = ', '.join(map(ident, names))
        q, stage = qualified(table), '_merge_%d' % n
        sql.append('create temp table %s on commit drop as select %s from %s with no data;' % (stage, collist, q))
        sql.append('copy %s (%s) from stdin;' % (stage, collist))
        for r in rows:
            line = '\t'.join(r[i] for i in keep)
            sql.append(remap_re.sub(lambda m: remap[m.group(0)], line) if remap_re else line)
        sql.append('\\.')
        overriding = ' overriding system value' if any(columns[table][c] for c in names) else ''
        pk = primary.get(table)
        differ = '0'
        if pk and all(c in names for c in pk):
            same = ' and '.join('l.%s = m.%s' % (ident(c), ident(c)) for c in pk)
            row = lambda al: 'row(%s)::text' % ', '.join('%s.%s' % (al, ident(c)) for c in names)
            differ = '(select count(*) from %s m join %s l on %s where %s <> %s)' % (stage, q, same, row('l'), row('m'))
        where = ''
        if table not in unique:  # nothing to conflict on: leave out rows that are already there as they are
            where = ' where not exists (select 1 from %s l where row(%s)::text = row(%s)::text)' % (
                q, ', '.join('l.' + ident(c) for c in names), ', '.join('m.' + ident(c) for c in names))
        sql.append('insert into _merge_report select %d, %s, (select count(*) from %s), 0, %s;'
                   % (n, literal(table), stage, differ))
        sql.append('with i as (insert into %s (%s)%s select %s from %s m%s on conflict do nothing returning 1) '
                   'update _merge_report set added = (select count(*) from i) where ord = %d;'
                   % (q, collist, overriding, ', '.join('m.' + ident(c) for c in names), stage, where, n))
        # The next generated id must come after the ones added. Not in a dry run: setval is not undone by a rollback.
        for c in names if a.apply else []:
            if (table, c) in sequences:
                seq = sequences[table, c]
                sql.append('select setval(%s, greatest((select max(%s) from %s), (select last_value from %s)));'
                           % (literal(seq), ident(c), q, seq))
    if fks:
        sql.append("""do $$ declare bad text; begin
  select string_agg(format('foreign key %%s: %%s more dangling rows', n.fk, n.n - o.n), '; ') into bad
    from (%s) n join _merge_fk o on o.fk = n.fk where n.n > o.n;
  if bad is not null then raise exception 'the merge would leave rows pointing at nothing: %%', bad; end if;
end $$;""" % orphan_counts(fks))
    sql.append("select 'REPORT ' || coalesce(jsonb_agg(to_jsonb(r) order by r.ord), '[]'::jsonb)::text from _merge_report r;")
    sql.append('commit;' if a.apply else 'rollback;')

    if a.apply and not a.no_backup:
        back_up(a.workload)
    out = live.run('\n'.join(sql) + '\n')
    report = json.loads(next(l for l in out.splitlines() if l.startswith('REPORT '))[len('REPORT '):])

    print('%s  %s -> %s' % ('MERGED' if a.apply else 'DRY RUN (rolled back)', a.backup, a.workload))
    print('accounts: %d new, %d already in the live database under another id (their rows move to it)'
          % (new_accounts, len(remap)))
    print('%-40s %8s %8s %8s' % ('table', 'backup', 'added', 'differ'))
    for r in report:
        print('%-40s %8d %8d %8d' % (r['t'], r['backup_rows'], r['added'], r['differ']))
    print('differ: the same key holds something else in the live database; the live row was kept.')
    for r in report:
        if r['differ'] and r['t'].startswith('public.'):
            notes.append('%s: look at the %d differing rows. With numeric ids they can be different records '
                         'that happen to share a number' % (r['t'], r['differ']))
    files(a, archive)
    for n in notes:
        print('note: ' + n)
    if not a.apply:
        print('nothing was changed; run again with --apply')


def files(a, archive):
    """Stored files the live database does not have. Never overwrites one."""
    dirs = [d for d in (os.path.join(DATA_ROOT, p, a.workload) for p in os.listdir(DATA_ROOT)) if os.path.isdir(d)]
    if len(dirs) != 1:
        die('data dir of %s not found' % a.workload)
    root = os.path.realpath(os.path.join(dirs[0], '.tinbase', 'storage'))
    owner = os.stat(dirs[0])
    added = there = 0
    with tarfile.open(archive) as tar:
        for m in tar:
            name = os.path.normpath(m.name)
            if not m.isfile() or not name.startswith('storage/'):
                continue
            dest = os.path.join(root, name[len('storage/'):])
            if os.path.commonpath([root, os.path.realpath(dest)]) != root:
                die('unsafe path in the archive: ' + m.name)
            if os.path.lexists(dest):
                there += 1
                continue
            added += 1
            if not a.apply:
                continue
            parent, made = os.path.dirname(dest), []
            while not os.path.isdir(parent):
                made.append(parent)
                parent = os.path.dirname(parent)
            for d in reversed(made):
                os.mkdir(d, 0o755)
                os.chown(d, owner.st_uid, owner.st_gid)
            with tar.extractfile(m) as src, open(dest, 'xb') as dst:
                shutil.copyfileobj(src, dst)
            os.chown(dest, owner.st_uid, owner.st_gid)
    print('files: %d %s, %d already there' % (added, 'added' if a.apply else 'to add', there))


if __name__ == '__main__':
    main()
