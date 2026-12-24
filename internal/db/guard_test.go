package db

import (
	"errors"
	"testing"
)

const (
	onBoth     = "both"
	onPostgres = enginePostgres
	onMySQL    = engineMySQL
)

type guardCase struct{ on, sql string }

func enginesOf(on string) []string {
	if on == onBoth {
		return []string{enginePostgres, engineMySQL}
	}
	return []string{on}
}

var refusedTexts = []guardCase{
	{onBoth, `delete from users`},
	{onBoth, `DELETE FROM users`},
	{onBoth, `dElEtE fRoM users`},
	{onBoth, " \n\t delete from users"},
	{onBoth, `/* select */ delete from users`},
	{onBoth, "-- select\ndelete from users"},
	{onBoth, `/* a /* nested */ select */ delete from users`},
	{onBoth, `select 1; delete from users`},
	{onBoth, `select 1;delete from users;`},
	{onBoth, `select 1; select 2`},
	{onBoth, `select ';' ; drop table users`},
	{onPostgres, "select 1 -- x\r; delete from users"},
	{onBoth, `select 1 /* ; */ ; delete from users`},
	{onBoth, `select $$a$$; delete from users`},
	{onBoth, `select $t$ ' $t$ ; delete from users`},
	{onBoth, `select 'a\'; delete from users; -- '`},
	{onBoth, `select E'\''; delete from users; --'`},
	{onBoth, `select "a;b" from t; delete from users`},
	{onBoth, `with d as (delete from users returning *) select * from d`},
	{onBoth, `WITH x AS (UPDATE users SET a = 1 RETURNING *) SELECT * FROM x`},
	{onBoth, `with x as (insert into users values (1) returning *) select * from x`},
	{onBoth, `with x as (select 1) delete from users`},
	{onBoth, `explain analyze delete from users`},
	{onBoth, `EXPLAIN (ANALYZE, BUFFERS) update users set a = 1`},
	{onBoth, `explain/**/analyze/**/insert into users values (1)`},
	{onBoth, `select * into newtable from users`},
	{onBoth, `select * from users into outfile '/tmp/x'`},
	{onBoth, `select * from users INTO/**/DUMPFILE '/tmp/x'`},
	{onBoth, `select * from users for update`},
	{onBoth, `select * from users FOR/* */NO KEY UPDATE`},
	{onBoth, `select * from users for share`},
	{onBoth, `select * from users lock in share mode`},
	{onBoth, `select pg_read_file('/etc/passwd')`},
	{onBoth, `select PG_READ_FILE ('/etc/passwd')`},
	{onBoth, `select pg_catalog."pg_read_file"('/etc/passwd')`},
	{onBoth, `select pg_read_file/**/('/etc/passwd')`},
	{onBoth, `select lo_import('/etc/passwd')`},
	{onBoth, `select * from dblink('dbname=x', 'delete from users') as t(a int)`},
	{onBoth, `select pg_terminate_backend(123)`},
	{onBoth, `select set_config('default_transaction_read_only', 'off', false)`},
	{onBoth, `select query_to_xml('select pg_terminate_backend(1)', true, true, '')`},
	{onBoth, `select load_file('/etc/passwd')`},
	{onMySQL, `select /*! 1; delete from users */ 1`},
	{onMySQL, `select 1 /*!50000 into outfile '/tmp/x' */`},
	{onPostgres, `select U&"pg_read\005ffile"('/etc/passwd')`},
	{onMySQL, "select 1 # x\n; delete from users"},
	{onMySQL, `select 1 --1; delete from users`},
	{onMySQL, `select $$ ' $$ into outfile '/tmp/x' -- '`},
	{onBoth, `select 1into newtable`},
	{onBoth, `set session transaction read write`},
	{onBoth, `commit`},
	{onBoth, `drop table users`},
	{onBoth, `(delete from users)`},
	{onBoth, `select 'unterminated`},
	{onBoth, `select 1 /* unterminated`},
	{onBoth, "select 1\x00; delete from users"},
	{onBoth, ``},
	{onBoth, `;`},
	{onBoth, `-- only a comment`},
}

var honestReads = []guardCase{
	{onBoth, `select 1`},
	{onBoth, `SELECT * FROM users WHERE name = 'delete from users'`},
	{onBoth, `select * from users where note = 'a;b';`},
	{onPostgres, `select id from "update"`},
	{onMySQL, "select `delete` from t"},
	{onBoth, "-- the newest\nselect 1"},
	{onBoth, `/* delete */ select 1`},
	{onBoth, `with a as (select 1) select * from a`},
	{onBoth, `show tables`},
	{onMySQL, `show create table users`},
	{onPostgres, `show search_path`},
	{onBoth, `explain select * from users`},
	{onBoth, `explain analyze select * from users`},
	{onBoth, `describe users`},
	{onPostgres, `table users`},
	{onBoth, `values (1, 'a'), (2, 'b')`},
	{onBoth, `(select 1) union (select 2)`},
	{onPostgres, `select $$drop table x;$$ as s`},
	{onPostgres, `select E'it\'s'`},
	{onBoth, `select replace(name, 'a', 'b') from users`},
	{onBoth, `select 'it''s'`},
	{onBoth, `select count(*), max(created_at) from orders group by 1`},
	{onBoth, `select * from users limit 10 offset 5;`},
	{onBoth, `select 1.5e3, 0x1F, .5`},
	{onBoth, `select updated_at, deleted from users`},
	{onBoth, `select * from t where a like '100\%'`},
}

func TestF26_guardRefuses(t *testing.T) {
	if len(refusedTexts) < 40 {
		t.Fatalf("only %d texts", len(refusedTexts))
	}
	for _, c := range refusedTexts {
		for _, engine := range enginesOf(c.on) {
			if err := checkRead(engine, c.sql); !errors.Is(err, errNotARead) {
				t.Errorf("%s accepted %q", engine, c.sql)
			}
		}
	}
	if errNotARead.DataCode != "failed_precondition" {
		t.Errorf("code %q", errNotARead.DataCode)
	}
}

func TestF26_guardAllowsReads(t *testing.T) {
	if len(honestReads) < 20 {
		t.Fatalf("only %d texts", len(honestReads))
	}
	for _, c := range honestReads {
		for _, engine := range enginesOf(c.on) {
			if err := checkRead(engine, c.sql); err != nil {
				t.Errorf("%s refused %q", engine, c.sql)
			}
		}
	}
}

func TestF26_guardUnknownEngine(t *testing.T) {
	if err := checkRead("sqlite", "select 1"); !errors.Is(err, errNotARead) {
		t.Errorf("got %v", err)
	}
}
