VERSION = "1.0.0"


def greeting():
    return "hello from basalt CI v" + VERSION


if __name__ == "__main__":
    print(greeting())
