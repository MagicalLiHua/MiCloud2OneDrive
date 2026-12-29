package io.github.huali.micloud2onedrive;

import java.nio.file.Files;
import java.nio.file.Paths;

/** Offline checks: the gallery PUT path cannot use a substituted source. */
public final class GalleryPilotAlbumTest {
    public static void main(String[] args) throws Exception {
        if (args.length!=3) throw new AssertionError();
        for (int i=0;i<3;i++) {
            byte[] b=Files.readAllBytes(Paths.get(args[i]));
            if (!GalleryPilotAlbum.accepts(i,b) || GalleryPilotAlbum.accepts((i+1)%3,b)) throw new AssertionError();
            b[b.length/2]^=1;
            if (GalleryPilotAlbum.accepts(i,b)) throw new AssertionError();
        }
        System.out.println("gallery-source-pins: PASS");
    }
}
