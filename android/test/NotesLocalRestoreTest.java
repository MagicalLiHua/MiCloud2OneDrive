package io.github.huali.micloud2onedrive;

import org.json.JSONArray;
import org.json.JSONObject;

/** Run on Android with the module classes and platform org.json. No app data or network. */
public final class NotesLocalRestoreTest {
    private static void check(boolean condition) { if (!condition) throw new AssertionError(); }
    public static void main(String[] args) throws Exception {
        String m = "M2OD-R8-NOTE-ABCDE", d = "0123456789012345678901234567890123456789";
        check(NotesLocalRestore.valid(m,d,51,1800,100));
        check(!NotesLocalRestore.valid(m,d,51,1800,1800));
        check(!NotesLocalRestore.valid(m,d,51,300101,100));
        check(!NotesLocalRestore.valid(m,d+"/",51,1800,100));
        check(!NotesLocalRestore.valid(m,d,0,1800,100));
        check(!NotesLocalRestore.valid("other",d,51,1800,100));
        JSONObject ref = new JSONObject().put("fileId","nm_i_"+d).put("digest",d).put("mimeType","image/jpeg");
        JSONArray refs = new JSONArray().put(ref);
        JSONObject note = new JSONObject().put("type","note").put("status","normal")
            .put("extraInfo",new JSONObject().put("title",m+" V1").toString())
            .put("setting",new JSONObject().put("data",refs));
        JSONObject data = new JSONObject().put("entries",new JSONArray().put(note)).put("lastPage",true);
        JSONObject payload = new JSONObject().put("data",data).put("code",0).put("result","ok");
        check(NotesLocalRestore.matches(payload,m,d));
        check(!NotesLocalRestore.matches(payload,m+"X",d));
        data.put("lastPage",false); check(!NotesLocalRestore.matches(payload,m,d));
        data.put("lastPage",true); note.put("status","deleted"); check(!NotesLocalRestore.matches(payload,m,d));
        note.put("status","normal"); ref.put("fileId","alien"); check(!NotesLocalRestore.matches(payload,m,d));
        ref.put("fileId","nm_i_"+d); refs.put(ref); check(!NotesLocalRestore.matches(payload,m,d));
        System.out.println("local-restore: PASS");
    }
}
