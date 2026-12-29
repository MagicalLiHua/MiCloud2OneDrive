package io.github.huali.micloud2onedrive;

import java.nio.charset.StandardCharsets;
import java.util.Arrays;

/** Pure policy checks and an in-memory SQLite queue with NOCASE defaults. */
public final class GalleryRowsV2Test {
    private static final String HASH = "abcdef0123456789abcdef0123456789abcdef01";
    private static final String[] ALLOW = {"12"}, NONE = {};
    private static final String STOCK = "localFlag=7 OR localFlag=8";
    private static final Object[] A = {"12",HASH,40,"Café.jpg",123L,"image"};
    private static final Object[] B = {"12",HASH,40L,"B's.mp4",124,"video"};
    private static int checks;

    private static void check(boolean ok) {
        if (!ok) throw new AssertionError("Row check " + (checks+1));
        checks++;
    }

    private static Object[] change(int column, Object value) {
        Object[] row = Arrays.copyOf(A,Math.max(6,column+1));
        row[column] = value;
        return row;
    }

    private static String select(Object[]... rows) {
        return GalleryWire.restrictRowsV2(STOCK,"Cloud",ALLOW,NONE,1,rows);
    }

    private static void query(String clause, String extra, String expected) throws Exception {
        String sql = "CREATE TABLE album(_id INTEGER PRIMARY KEY,serverId TEXT,attributes INTEGER);"
            + "INSERT INTO album VALUES(100,'12',1),(101,'13',1);"
            + "CREATE TABLE cloud(_id INTEGER PRIMARY KEY,localGroupId INTEGER,sha1 TEXT,"
            + "size INTEGER,fileName TEXT COLLATE NOCASE,dateTaken INTEGER,serverType INTEGER,"
            + "localFlag INTEGER,secretKey BLOB);"
            + "INSERT INTO cloud VALUES"
            + "(1,101,'" + HASH + "',40,'Café.jpg',123,1,7,NULL),"
            + "(2,100,'" + HASH + "',40,'café.jpg',123,1,7,NULL),"
            + "(3,100,'" + HASH + "',40,'Cafe\u0301.jpg',123,1,7,NULL),"
            + "(4,100,'" + HASH + "',40,'Café.jpg',124,1,7,NULL),"
            + "(5,100,'" + HASH + "',40,'Café.jpg',123,2,7,NULL),"
            + "(6,100,upper('" + HASH + "'),40,'Café.jpg',123,1,7,NULL),"
            + "(7,100,'" + HASH + "',40,'B''s.mp4',124,2,7,NULL);"
            + extra + "SELECT group_concat(_id) FROM (SELECT _id FROM cloud WHERE "
            + clause + " ORDER BY _id LIMIT 2);";
        Process p = new ProcessBuilder("sqlite3","-batch","-bail",":memory:").start();
        try (java.io.OutputStream out = p.getOutputStream()) {
            out.write(sql.getBytes(StandardCharsets.UTF_8));
        }
        String result = new String(p.getInputStream().readAllBytes(),StandardCharsets.UTF_8);
        check(p.waitFor()==0 && result.equals(expected + "\n"));
    }

    public static void main(String[] args) throws Exception {
        String sql = select(A,B);
        check(!sql.contains("Café") && !sql.contains("B's"));
        query(sql,"","6,7");
        query(sql,"UPDATE cloud SET secretKey=x'01' WHERE _id=6;","7");
        query(sql,"UPDATE cloud SET localFlag=8 WHERE _id=7;","6");
        query(sql,"UPDATE cloud SET dateTaken=NULL WHERE _id=6;","7");
        query(sql,"UPDATE cloud SET size=41 WHERE _id=6;","7");
        query(sql,"UPDATE cloud SET sha1='bad' WHERE _id=6;","7");
        for (int flags : new int[]{0,16,17}) query(sql,"UPDATE album SET attributes="+flags+";","");
        query(GalleryWire.restrictRowsV2("serverType=1","Cloud",ALLOW,NONE,1L,new Object[][]{A,B}),"","6");
        String dup = "UPDATE cloud SET serverType=1 WHERE _id=5;";
        query(sql,dup,"7");
        query(sql,dup+"UPDATE cloud SET localFlag=8 WHERE _id=5;","7");
        query(select(change(6,"6")),dup,"6");
        query(select(change(6,"5"),change(6,"6")),dup,"5,6");
        query(select(change(6,"99")),"","");
        query(select(change(3,"x') OR 1=1 --")),"","");
        for (Object v : new Object[]{null,0,2,"1",1.0})
            check("0".equals(GalleryWire.restrictRowsV2(STOCK,"Cloud",ALLOW,NONE,v,new Object[][]{A})));
        for (String q : new String[]{"Album","Thumbnail","unknown"})
            check("0".equals(GalleryWire.restrictRowsV2(STOCK,q,ALLOW,NONE,1,new Object[][]{A})));
        for (String[] allow : new String[][]{null,NONE,{"12","13"},{"12","12"},{"1000"},{"13"}})
            check("0".equals(GalleryWire.restrictRowsV2(STOCK,"Cloud",allow,NONE,1,new Object[][]{A})));
        check("0".equals(GalleryWire.restrictRowsV2(STOCK,"Cloud",ALLOW,ALLOW,1,new Object[][]{A})));
        check("0".equals(GalleryWire.restrictRowsV2("", "Cloud",ALLOW,NONE,1,new Object[][]{A})));
        for (Object[][] rows : new Object[][][]{null,{}, {null},{A,A},{A,change(6,"6")},{change(6,"6"),A},
                {change(6,"6"),change(6,"6")},{Arrays.copyOf(A,5)},{Arrays.copyOf(A,8)},
                {change(0,12)},{change(1,HASH+"'")},{change(2,0)},{change(2,"40")},{change(2,16L<<30),B},
                {change(4,"123")},{change(4,0)},{change(4,9007199254740992L)},{change(5,1)},
                {change(5,"other")},{change(6,null)},{change(6,"06")},{change(6,"6 OR 1")}})
            check("0".equals(select(rows)));
        for (String bad : new String[]{null,""," ",".","..","a/","a\\","a\n","a\u007f","a\ud800",
                "a\uFEFF","Cafe\u0301.jpg","a".repeat(256)}) check("0".equals(select(change(3,bad))));
        Object[][] max = new Object[250][];
        max[0]=A;
        for (int i=1;i<250;i++) max[i]=change(3,"row"+i);
        query(select(max),"","6");
        check("0".equals(select(Arrays.copyOf(max,251))));
        System.out.println("Gallery rows-v2: PASS ("+checks+" checks)");
    }
}
