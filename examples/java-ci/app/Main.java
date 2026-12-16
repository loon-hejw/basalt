public class Main {
    static final String VERSION = "1.0.0";

    static String greeting() {
        return "hello from basalt CI v" + VERSION;
    }

    public static void main(String[] args) {
        System.out.println(greeting());
    }
}
