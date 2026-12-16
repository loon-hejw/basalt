// Dependency-free test: exits non-zero on failure so the pipeline stage fails.
public class TestMain {
    public static void main(String[] args) {
        String g = Main.greeting();
        if (!g.startsWith("hello from basalt CI")) {
            System.err.println("FAIL: unexpected greeting: " + g);
            System.exit(1);
        }
        if (!g.contains(Main.VERSION)) {
            System.err.println("FAIL: greeting missing version " + Main.VERSION);
            System.exit(1);
        }
        System.out.println("OK: greeting test passed");
    }
}
