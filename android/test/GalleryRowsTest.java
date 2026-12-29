package io.github.huali.micloud2onedrive;

import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.util.Arrays;
import java.util.Locale;

/** Synthetic SQLite queue; no Android, device data or network required. */
public final class GalleryRowsTest {
    private static final String A = "abcdef0123456789abcdef0123456789abcdef01";
    private static final String B = "1123456789abcdef0123456789abcdef01234567";
    private static final String[] ALBUMS = {"12", "23"}, NONE = {};
    private static final Object[] FIRST = {"12", A, 40}, SECOND = {"23", B, 50L};
    private static final Object[][] ROWS = {FIRST, SECOND};
    private static final String STOCK = "localFlag = 7 OR localFlag = 8";

    private static void check(boolean ok) {
        if (!ok) throw new AssertionError("Row filter mismatch");
    }

    private static String select(Object[][] rows) throws Exception {
        return GalleryWire.restrictRows(STOCK, "Cloud", ALBUMS, NONE, rows);
    }

    private static String query(String clause, String extra) throws Exception {
        String sql = "CREATE TABLE album(_id INTEGER PRIMARY KEY,serverId TEXT);"
            + "CREATE TABLE cloud(_id INTEGER PRIMARY KEY,localGroupId INTEGER,sha1 TEXT,"
            + "size INTEGER,localFlag INTEGER,secretKey BLOB,serverType INTEGER);"
            + "INSERT INTO album VALUES(101,12),(102,23),(103,34);"
            + "INSERT INTO cloud VALUES"
            + "(1,101,'" + B + "',50,7,NULL,1)," // valid pair, wrong album
            + "(2,101,'" + A + "',50,7,NULL,1)," // right digest, wrong size
            + "(3,102,'" + A + "',50,7,NULL,2)," // right size, wrong digest
            + "(4,103,'" + A + "',40,7,NULL,1),"
            + "(5,101,'" + A.toUpperCase(Locale.ROOT) + "',40,7,NULL,1),"
            + "(6,102,'" + B + "',50,7,NULL,2),"
            + "(7,101,'" + A + "',40,0,NULL,1);"
            + extra + "SELECT group_concat(_id) FROM (SELECT _id FROM cloud WHERE " + clause
            + " ORDER BY _id LIMIT 2);";
        Process p = new ProcessBuilder("sqlite3", "-batch", "-bail", ":memory:", sql).start();
        try (BufferedReader r = new BufferedReader(new InputStreamReader(p.getInputStream()))) {
            String result = r.readLine();
            check(r.readLine() == null && p.waitFor() == 0);
            return result;
        }
    }

    public static void main(String[] args) throws Exception {
        String[] excluded = {"23"};
        String steady = GalleryWire.restrict(STOCK,"Cloud","steady",NONE,excluded,true,false);
        String secret = "UPDATE album SET serverId=1000 WHERE _id=101;";
        check("3,4".equals(query(GalleryWire.restrict(STOCK,"Cloud","steady",NONE,NONE,false,false),secret)));
        check("4".equals(query(steady,secret)));
        check("".equals(query(steady,secret + "UPDATE album SET serverId=0 WHERE _id=103;")));
        check("".equals(query(steady,secret + "UPDATE cloud SET secretKey=x'01' WHERE _id=4;")));
        check("".equals(query(steady,secret + "UPDATE cloud SET localFlag=8 WHERE _id=4;")));
        check("0".equals(GalleryWire.restrict(STOCK,"Album","steady",NONE,excluded,true,false)));
        check("0".equals(GalleryWire.restrict(STOCK,"Cloud","steady",ALBUMS,NONE,false,false)));
        for (String mode : new String[]{"off","unknown"}) {
            check("0".equals(GalleryWire.restrict(STOCK,"Cloud",mode,NONE,NONE,false,false)));
        }

        // Legacy hook receives an unknown mode, not an album-wide fallback.
        check("0".equals(GalleryWire.restrict(STOCK,"Cloud","rows",ALBUMS,NONE,false,true)));
        for (String q : new String[]{"Album","Thumbnail","Unknown"}) {
            check("0".equals(GalleryWire.restrictRows(STOCK,q,ALBUMS,NONE,ROWS)));
        }
        check("0".equals(GalleryWire.restrictRows(STOCK,"Cloud",ALBUMS,new String[]{"12"},ROWS)));
        for (Object[][] bad : new Object[][][]{
                null, {}, {FIRST}, {FIRST,FIRST,SECOND}, {FIRST,null}, {FIRST,{"23",A}},
                {FIRST,{"23",B,"50"}}, {FIRST,{"23",B,0}}, {FIRST,{"23",B,1.5}},
                {FIRST,{"23",B,16L<<30}}, {FIRST,{"23",B + "' OR 1=1",3}},
                {FIRST,{"23) OR 1=1",B,3}}, {FIRST,{23,B,50}}, {FIRST,{"34",B,50}}
        }) check("0".equals(select(bad)));

        String clause = select(ROWS);
        check("5,6".equals(query(clause,"")));
        check("6".equals(query(clause,"UPDATE cloud SET secretKey=x'01' WHERE _id=5;")));
        check("5".equals(query(clause,"UPDATE cloud SET localFlag=8 WHERE _id=6;")));
        check("5".equals(query(clause,"UPDATE cloud SET serverType=0 WHERE _id=6;")));
        check("6".equals(query(clause,"UPDATE cloud SET localFlag=7 WHERE _id=7;")));
        check("6".equals(query(clause,"UPDATE cloud SET localFlag=8 WHERE _id=7;")));
        check("5".equals(query(GalleryWire.restrictRows("serverType=1","Cloud",ALBUMS,NONE,ROWS),"")));
        Object[][] max = Arrays.copyOf(ROWS,250);
        for (int i=2; i<max.length; i++) max[i] = new Object[]{"23",B,1000+i};
        check("5,6".equals(query(select(max),"")));
        Object[][] tooMany = Arrays.copyOf(max,251);
        tooMany[250] = new Object[]{"12",A,99999};
        check("0".equals(select(tooMany)));
        System.out.println("Gallery row selection: PASS");
    }
}
